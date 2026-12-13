#!/usr/bin/env python3
"""Recount admin route registrations and OpenAPI operations against the capability inventory.

Usage: capability_inventory.py [--root DIR] [--sites] [--check]

Read-only: prints counts and differences as JSON and writes nothing. It
compares (method, path) pairs and their counts with the inventory; it does not
validate a record's state, operation ID, UI evidence or permissions. --check
exits 1 when the inventory and the source disagree or a registration cannot be
resolved, and 2 when an input is missing or has an unexpected shape. Without
--check the exit status is 0 even for differences and unresolved calls.

A call on a router whose path is neither a string literal nor a const with an
unambiguous binding is listed under "unresolved" instead of being dropped, as
is a verb the inventory does not record or a methodless Handle without the
GET/HEAD guard that makes /metrics a GET. A router assembled in one file and
mounted from another is counted from its own root. Dashboard client calls are
not read.
"""
import argparse
import json
import re
import sys
from collections import Counter
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
HANDLERS = "services/admin/handlers"
OPENAPI = "docs/api/admin.openapi.yaml"
INVENTORY = "docs/ui-capability-matrix.json"
HTTP_METHODS = ("get", "post", "put", "patch", "delete", "head", "options")
METHOD_CONSTS = {f"http.Method{name}": name.upper() for name in
                 ("Get", "Post", "Put", "Patch", "Delete", "Head", "Options")}
UNINVENTORIED = ("Head", "Options", "Connect", "Trace")
PATH_ITEM_KEYS = ("$ref", "summary", "description", "servers", "parameters")
RECORD_FIELDS = ("method", "path", "state")
# Differences that fail --check. A registered but undocumented route is only
# listed: the inventory records it as `partial`, which this count cannot check.
CHECKED = ("unresolved", "registered_absent_from_inventory",
           "inventory_absent_from_source", "openapi_not_registered")

VERB_CALL = re.compile(r"\.\s*(Get|Post|Put|Patch|Delete|Head|Options|Connect|Trace|Method|MethodFunc|Handle)\s*\(")
MOUNT = re.compile(r"\.\s*Mount\s*\(")
GROUP = re.compile(r"\.\s*Route\s*\(")
FUNC = re.compile(r"(?m)^func\b")
PARAM_LIST = re.compile(r"\bfunc\s*(?:\(\s*[^)]*\)\s*)?\w*\s*\(")
CONST = re.compile(r'^\s*const\s+(\w+)\s*=\s*"(/[^"\\]*)"$', re.M)
ASSIGNED = (re.compile(r"(\w+(?:\s*,\s*\w+)*)\s*:="), re.compile(r"\bvar\s+(\w+(?:\s*,\s*\w+)*)"))
ROUTER_TYPE = re.compile(r"\b(\w+)\s+chi\.Router\b")
ROUTER_VALUE = re.compile(r"\b(\w+)\s*:?=\s*(?:chi\.NewRouter\(\)|[\w.]+\.(?:Route|With|Group)\()")
NAMED_PATH = re.compile(r'^(\w+)(?:\s*\+\s*"([^"\\]*)")?$')
CLOSURE = re.compile(r"^func\s*\(\s*(\w+)")
NOT_A_ROUTE = object()


def fill(fragment):
    """The fragment with every character but newline replaced by a space."""
    return re.sub(r"[^\n]", " ", fragment)


def quoted_end(text, index):
    """Index after the string or rune literal that starts at text[index]."""
    quote = text[index]
    if quote == "`":
        return text.index("`", index + 1) + 1
    index += 1
    while text[index] != quote:
        index += 2 if text[index] == "\\" else 1
    return index + 1


def comment_end(text, index):
    """Index after the comment that starts at text[index]."""
    if text[index:index + 2] == "//":
        end = text.find("\n", index)
        return len(text) if end < 0 else end
    return text.index("*/", index) + 2


def blanked(text):
    """(code, plain): the source with comments blanked in both and string contents
    blanked in `code`; lengths, offsets and line numbers are unchanged."""
    code, plain, index = [], [], 0
    while index < len(text):
        if text[index] in "\"'`":
            end = quoted_end(text, index)
            literal = text[index:end]
            plain.append(literal)
            code.append(text[index] + fill(literal[1:-1]) + literal[-1])
        elif text[index:index + 2] in ("//", "/*"):
            end = comment_end(text, index)
            blank = fill(text[index:end])
            plain.append(blank)
            code.append(blank)
        else:
            end = index + 1
            plain.append(text[index])
            code.append(text[index])
        index = end
    return "".join(code), "".join(plain)


def arguments(text, opening):
    """Top-level arguments of the parenthesized list whose '(' is text[opening]."""
    args, start, depth, index = [], opening + 1, 0, opening + 1
    while depth or text[index] != ")":
        char = text[index]
        if char in "\"'`":
            index = quoted_end(text, index)
            continue
        if char in "([{":
            depth += 1
        elif char in ")]}":
            depth -= 1
        elif not depth and char == ",":
            args.append(text[start:index].strip())
            start = index + 1
        index += 1
    args.append(text[start:index].strip())
    return [arg for arg in args if arg]


def opening_paren(text, close):
    """Index of the '(' that matches the ')' at text[close - 1]."""
    depth = 0
    for index in range(close - 1, -1, -1):
        if text[index] == ")":
            depth += 1
        elif text[index] == "(":
            depth -= 1
            if not depth:
                return index
    raise ValueError("unbalanced parentheses")


def closing_brace(text, opening):
    """Index after the '}' that matches the '{' at text[opening]."""
    depth = 0
    for index in range(opening, len(text)):
        if text[index] == "{":
            depth += 1
        elif text[index] == "}":
            depth -= 1
            if not depth:
                return index + 1
    raise ValueError("unbalanced braces")


def enclosing_block(text, offset):
    """(start, end) of the innermost block that contains text[offset]."""
    depth = 0
    for index in range(offset - 1, -1, -1):
        if text[index] == "}":
            depth += 1
        elif text[index] == "{" and not depth:
            return index, closing_brace(text, index)
        elif text[index] == "{":
            depth -= 1
    raise ValueError("declaration outside every block")


def function_ranges(code):
    """(start, end) offsets of the top-level functions. A body ends at the first
    closing brace of its own nesting that begins a line."""
    ranges = []
    for func in FUNC.finditer(code):
        depth = 0
        for index in range(func.start(), len(code)):
            if code[index] in "([{":
                depth += 1
            elif code[index] in ")]}":
                depth -= 1
                if code[index] == "}" and not depth and code[index - 1] == "\n":
                    ranges.append((func.start(), index + 1))
                    break
        else:
            raise ValueError(f"unterminated function at offset {func.start()}")
    return ranges


def receiver(code, dot):
    """(base name, chain start) of the `name.part(...).part` chain that ends at
    code[dot]; the base is None when the text before the dot is not such a chain."""
    index, base = dot, None
    while True:
        if code[index - 1:index] == ")":
            index = opening_paren(code, index)
        name = re.search(r"[A-Za-z_]\w*$", code[:index])
        if not name:
            return base, index
        base, index = name[0], name.start()
        if code[index - 1:index] != ".":
            return base, index
        index -= 1


def bound_names(code):
    """Names that a short declaration, a var declaration or a function parameter
    can bind in `code`: each can shadow a const of the same name."""
    names = set()
    for pattern in ASSIGNED:
        names.update(name for group in pattern.findall(code) for name in re.findall(r"\w+", group))
    for match in PARAM_LIST.finditer(code):
        for part in arguments(code, match.end() - 1):
            name = re.match(r"\s*(\w+)", part)
            if name:
                names.add(name[1])
    return names


def call_shape(verb, args):
    """(method constant for Method/MethodFunc, else the verb name; path expression)
    of a call with a chi registration's arity, else None."""
    if verb in ("Method", "MethodFunc"):
        return (args[0], args[1]) if len(args) == 3 else None
    return (verb, args[0]) if len(args) == 2 else None


def join(prefix, path):
    return prefix.rstrip("/") + path


class Package:
    """Package-level const paths and the names that can shadow them."""

    def __init__(self):
        self.consts = {}
        self.ambiguous = set()
        self.shadowed = set()


class HandlerFile:
    """One non-test file of the admin handlers package."""

    def __init__(self, name, text):
        self.name = name
        self.code, self.plain = blanked(text)
        self.package = Package()
        self.declared = set(ROUTER_TYPE.findall(self.code)) | set(ROUTER_VALUE.findall(self.code))
        self.routers = set(self.declared)
        self.mounts, self.groups, self.issues = {}, [], []
        self.shared_consts, self.local_consts = [], []
        ranges = function_ranges(self.code)
        for const in CONST.finditer(self.plain):
            inside = next((f for f in ranges if f[0] <= const.start() < f[1]), None)
            if inside is None:
                self.shared_consts.append((const[1], const[2]))
                continue
            start, end = enclosing_block(self.code, const.start())
            self.local_consts.append((const[1], const[2], const.start(), end, bound_names(self.code[start:end])))

    def line(self, offset):
        return self.code.count("\n", 0, offset) + 1

    def const(self, name, offset):
        """The value of the const `name` visible at `offset`, or None when a shadowing
        declaration, a second declaration or a package ambiguity leaves it uncertain."""
        local = [c for c in self.local_consts if c[0] == name and c[2] < offset < c[3]]
        if local:
            return local[0][1] if len(local) == 1 and name not in local[0][4] else None
        if name in self.package.ambiguous or name in self.package.shadowed:
            return None
        return self.package.consts.get(name)

    def resolve(self, expression, offset):
        """The path of a literal, a const or a const with a "suffix"; None otherwise.
        A literal with an escape is not decoded."""
        if expression.startswith('"'):
            return expression[1:-1] if re.fullmatch(r'"[^"\\]*"', expression) else None
        named = NAMED_PATH.fullmatch(expression)
        if not named:
            return None
        value = self.const(named[1], offset)
        return None if value is None else value + (named[2] or "")

    def collect_groups(self):
        """Record each `router.Route("/prefix", func(param chi.Router) {` closure."""
        for match in GROUP.finditer(self.code):
            args = arguments(self.plain, match.end() - 1)
            closure = CLOSURE.match(args[1]) if len(args) == 2 else None
            if not closure:
                self.issues.append((self.line(match.start()), "route group has an unrecognized shape"))
                continue
            body = self.code.index("{", match.end() - 1)
            base, _ = receiver(self.code, match.start())
            self.groups.append((closure[1], args[0], base, match.start(), body, closing_brace(self.code, body) - 1))
            self.routers.add(closure[1])

    def collect_mounts(self):
        for match in MOUNT.finditer(self.code):
            args = arguments(self.plain, match.end() - 1)
            path, name = self.mounted_path(match.start(), args)
            if path is None:
                self.issues.append((self.line(match.start()), "mount has an unrecognized shape or an unresolvable prefix"))
            elif self.mounts.setdefault(name, path) != path:
                self.issues.append((self.line(match.start()), f"router name {name} is mounted at two paths"))
            else:
                self.routers.add(name)

    def mounted_path(self, offset, args):
        """(mounted path, router name) of a Mount call, or (None, name)."""
        if len(args) != 2 or not re.fullmatch(r"\w+", args[1]):
            return None, None
        outer, reason = self.prefix(receiver(self.code, offset)[0], offset)
        inner = self.resolve(args[0], offset)
        if outer is None or inner is None or not inner.startswith("/"):
            return None, args[1]
        return join(outer, inner), args[1]

    def prefix(self, name, offset, seen=()):
        """(mounted path, reason) of the router `name` at `offset`."""
        groups = [g for g in self.groups if g[0] == name and g[4] < offset < g[5]]
        if not groups:
            return self.mounts.get(name, ""), None
        if len(groups) > 1 or name in seen:
            return None, f"router name {name} is bound by two route groups"
        _, expression, base, at, _, _ = groups[0]
        outer, reason = self.prefix(base, at, seen + (name,))
        inner = self.resolve(expression, at)
        if outer is None or inner is None or not inner.startswith("/"):
            return None, "route group prefix cannot be resolved"
        return join(outer, inner), None

    def unrouted(self, base, expression):
        """A call on something not declared as a router is request or store access,
        unless its first argument is shaped like a route pattern."""
        if expression.startswith('"/') or NAMED_PATH.fullmatch(expression):
            return f"receiver {base} is not declared as a router"
        return NOT_A_ROUTE

    def method(self, verb, method, chain):
        """(HTTP method, reason) of a registration verb."""
        if verb in ("Method", "MethodFunc"):
            method = METHOD_CONSTS.get(method)
        elif verb == "Handle":
            # chi's Handle is methodless; the inventory counts the /metrics
            # handler as GET because a GET/HEAD guard precedes it.
            method = "GET" if "MethodGuard(http.MethodGet" in chain else None
        else:
            method = method.upper()
        if method is None or verb in UNINVENTORIED:
            return None, f"{verb} registration has no inventoried HTTP method"
        return method, None

    def path(self, expression, offset):
        """(path, reason) of a registration pattern."""
        path = self.resolve(expression, offset)
        if path is None:
            return None, "registration path cannot be resolved"
        if not path.startswith("/"):
            return None, "registration pattern does not start with a slash"
        return path, None

    def route(self, match, base, chain):
        """(method, path) of a registration, NOT_A_ROUTE for request or store access,
        or the reason a registration cannot be resolved."""
        shape = call_shape(match[1], arguments(self.plain, match.end() - 1))
        if shape is None:
            return NOT_A_ROUTE
        if base not in self.routers:
            return self.unrouted(base, shape[1])
        method, reason = self.method(match[1], shape[0], chain)
        path, problem = self.path(shape[1], match.start())
        reason = reason or problem
        if reason:
            return reason
        prefix, problem = self.prefix(base, match.start())
        return problem or (method, join(prefix, path))

    def sites(self):
        """([site], [unresolved call]) of this file."""
        unresolved = [{"file": self.name, "line": line, "reason": reason} for line, reason in self.issues]
        sites = []
        for match in VERB_CALL.finditer(self.code):
            base, start = receiver(self.code, match.start())
            route = self.route(match, base, self.code[start:match.start()])
            entry = {"file": self.name, "line": self.line(match.start())}
            if isinstance(route, str):
                unresolved.append(entry | {"reason": route})
            elif route is not NOT_A_ROUTE:
                sites.append(entry | {"method": route[0], "path": route[1]})
        return sites, unresolved


def handler_files(root):
    files = sorted(path for path in (root / HANDLERS).glob("*.go") if not path.name.endswith("_test.go"))
    if not files:
        raise ValueError(f"no handler files under {root / HANDLERS}")
    return files


def registrations(root):
    """Every registration site of the admin handlers, and the calls left unresolved."""
    files = [HandlerFile(path.name, path.read_text(encoding="utf-8")) for path in handler_files(root)]
    package = Package()
    for file in files:
        file.package = package
        package.shadowed |= bound_names(file.code)
        for name, value in file.shared_consts:
            if package.consts.setdefault(name, value) != value:
                package.ambiguous.add(name)
    sites, unresolved = [], []
    for file in files:
        file.collect_groups()
        file.collect_mounts()
        found, unknown = file.sites()
        sites += found
        unresolved += unknown
    return sites, unresolved


def indent_of(line):
    return len(line) - len(line.lstrip(" "))


def mapping_key(line):
    """(indent, key, value) of a `key: value` line."""
    match = re.match(r"^(\s*)([^\s#][^:]*?):(.*)$", line)
    if not match:
        raise ValueError(f"unreadable line in admin.openapi.yaml paths: {line.strip()!r}")
    return len(match[1]), match[2].strip(), match[3].strip().strip("#").strip()


def path_block(text):
    """Lines of the top-level `paths:` mapping, without blank and comment lines."""
    lines = text.splitlines()
    if lines.count("paths:") != 1:
        raise ValueError("admin.openapi.yaml needs exactly one top-level `paths:` key")
    block = []
    for line in lines[lines.index("paths:") + 1:]:
        if line and not line.startswith((" ", "#")):
            break
        block.append(line)
    return [line for line in block if line.strip() and not line.lstrip().startswith("#")]


def path_items(text):
    """[(path, [lines under it])]: every path key of the `paths:` mapping sits at one indent."""
    lines = path_block(text)
    if not lines:
        raise ValueError("`paths:` has no path items in admin.openapi.yaml")
    path_indent, items = indent_of(lines[0]), []
    for line in lines:
        if indent_of(line) != path_indent:
            if not items:
                raise ValueError("admin.openapi.yaml `paths:` starts with an indented line")
            items[-1][1].append(line)
            continue
        name = mapping_key(line)[1]
        if not name.startswith("/"):
            raise ValueError(f"unexpected path key in admin.openapi.yaml: {line.strip()!r}")
        items.append((name, []))
    return items


def refuse_nested(line, path):
    """Refuse an operation or path key indented under another one: it would be lost."""
    key = re.match(r"\s*(\S+?)\s*:(\s|$)", line)
    if key and (key[1] in HTTP_METHODS or key[1].startswith("/")):
        raise ValueError(f"nested key under {path} in admin.openapi.yaml: {line.strip()!r}")


def operation_key(name, value, path, line):
    """Whether a path-item key opens an operation, block or flow style; a key that
    is neither an operation nor a Path Item field is refused."""
    if name in HTTP_METHODS and (not value or value.startswith("{")):
        return True
    if name not in PATH_ITEM_KEYS:
        raise ValueError(f"unexpected key under {path} in admin.openapi.yaml: {line.strip()!r}")
    return False


def item_operations(path, lines):
    """(method, path) of the operations under one path item."""
    operations, key_indent = [], indent_of(lines[0]) if lines else None
    for position, line in enumerate(lines):
        indent = indent_of(line)
        if indent > key_indent:
            refuse_nested(line, path)
            continue
        if indent < key_indent:
            raise ValueError(f"inconsistent indentation under {path} in admin.openapi.yaml")
        _, name, value = mapping_key(line)
        if not operation_key(name, value, path, line):
            continue
        following = lines[position + 1] if position + 1 < len(lines) else ""
        if not value and indent_of(following) <= key_indent:
            raise ValueError(f"operation {name.upper()} {path} has no content in admin.openapi.yaml")
        operations.append((name.upper(), path))
    return operations


def openapi_operations(text):
    """(method, path) of each operation in the `paths:` mapping."""
    return [found for path, lines in path_items(text) for found in item_operations(path, lines)]


def array(holder, key):
    """A field that must be a JSON array."""
    value = holder.get(key)
    if not isinstance(value, list):
        raise ValueError(f"inventory field {key!r} must be a JSON array")
    return value


def inventory_records(root):
    """Every record of the inventory, in document order."""
    document = json.loads((root / INVENTORY).read_text(encoding="utf-8"))
    if not isinstance(document, dict) or not isinstance(document.get("rebinds", []), list):
        raise ValueError("the inventory must be a JSON object whose `rebinds` is an array")
    groups = [array(document, "capabilities")] + [array(rebind, "added") for rebind in document.get("rebinds", [])]
    records = []
    for group in groups:
        for record in group:
            if not isinstance(record, dict) or not all(isinstance(record.get(f), str) for f in RECORD_FIELDS):
                raise ValueError("an inventory record needs string method, path and state")
            records.append(record)
    return records


def differences(sites, operations, records):
    registered = Counter((site["method"], site["path"]) for site in sites)
    inventoried = Counter((record["method"], record["path"]) for record in records if record["state"] != "unavailable")
    documented = set(operations)
    return {
        "route_registration_sites": len(sites),
        "unique_method_path_pairs": len(registered),
        "methods": dict(sorted(Counter(site["method"] for site in sites).items())),
        "openapi_operations": len(operations),
        "openapi_paths": len({path for _, path in operations}),
        "registered_absent_from_inventory": sorted((registered - inventoried).elements()),
        "inventory_absent_from_source": sorted((inventoried - registered).elements()),
        "registered_not_in_openapi": sorted(set(registered) - documented),
        "openapi_not_registered": sorted(documented - set(registered)),
    }


def inventory_report(root):
    sites, unresolved = registrations(root)
    operations = openapi_operations((root / OPENAPI).read_text(encoding="utf-8"))
    records = inventory_records(root)
    report = differences(sites, operations, records)
    report["inventory_records"] = len(records)
    report["unresolved"] = unresolved
    return report, sites


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Recount admin routes and OpenAPI operations against the capability inventory.")
    parser.add_argument("--root", type=Path, default=ROOT,
                        help="repository root (default: the checkout holding this script)")
    parser.add_argument("--sites", action="store_true", help="also print every registration site")
    parser.add_argument("--check", action="store_true",
                        help="exit 1 when the inventory and the source disagree")
    options = parser.parse_args(argv)
    try:
        report, sites = inventory_report(options.root)
    except (OSError, ValueError, KeyError, IndexError, TypeError, AttributeError) as error:
        print(f"capability-inventory: cannot read the inputs: {error!r}", file=sys.stderr)
        return 2
    if options.sites:
        report["sites"] = sites
    print(json.dumps(report, indent=1))
    failed = [name for name in CHECKED if report[name]] if options.check else []
    for name in failed:
        print(f"capability-inventory: {name}: {len(report[name])}", file=sys.stderr)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
