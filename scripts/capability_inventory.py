#!/usr/bin/env python3
"""Recount admin route registrations and OpenAPI operations against the capability inventory.

Usage: capability_inventory.py [--root DIR] [--sites] [--check]

Read-only: prints counts and differences as JSON and writes nothing. It
compares (method, path) pairs and their counts with the inventory; it does not
validate a record's state, operation ID, UI evidence or permissions. --check
exits 1 for inventory/source drift, unmounted OpenAPI operations, undocumented
guard-pack registrations or unresolved registrations. It exits 2 with a message
on stderr and no JSON when an input is missing, has an unexpected shape or uses
syntax this reader does not support. Without
--check the exit status is 0 even for differences and unresolved calls. A pair
registered or recorded twice appears twice in the differences.

A registration whose receiver is not declared as a router in its file, whose
path is neither a string literal nor a const with an unambiguous binding, whose
verb the inventory does not record, or which is methodless without the exact
GET/HEAD guard that makes /metrics a GET is listed under "unresolved" instead
of being counted. A router assembled in one file and mounted from another is
counted from its own root. Dashboard client calls are not read.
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
METHODLESS = ("Handle", "HandleFunc")
PATH_ITEM_KEYS = ("$ref", "summary", "description", "servers", "parameters")
RECORD_FIELDS = ("method", "path", "state")
GUARD_PACK_PATH = "/api/guard-packs"
# Other undocumented routes are tracked without failing the check.
CHECKED = ("unresolved", "registered_absent_from_inventory",
           "inventory_absent_from_source", "openapi_not_registered", "guard_pack_routes_not_in_openapi")

VERB_CALL = re.compile(r"\.\s*(Get|Post|Put|Patch|Delete|Head|Options|Connect|Trace"
                       r"|Method|MethodFunc|Handle|HandleFunc)\s*\(")
MOUNT = re.compile(r"\.\s*Mount\s*\(")
GROUP = re.compile(r"\.\s*Route\s*\(")
FUNC = re.compile(r"(?m)^func\b")
PARAM_LIST = re.compile(r"\bfunc\s*(?:\(\s*[^)]*\)\s*)?\w*\s*\(")
# Applied to the copy with string contents blanked: the literal is all spaces.
CONST = re.compile(r'(?m)^\s*const\s+(\w+)\s*=\s*"(\s*)"$')
SHORT = re.compile(r"(\w+(?:\s*,\s*\w+)*)\s*:=")
VAR = re.compile(r"\bvar\s+(\w+)")
GROUPED = re.compile(r"\b(?:var|const|type)\s*\(")
ROUTER_TYPE = re.compile(r"\b(\w+)\s+chi\.Router\b")
NEW_ROUTER = re.compile(r"\b(\w+)\s*:?=\s*chi\.NewRouter\(\)")
ROUTER_VALUE = re.compile(r"\b(\w+)\s*:?=\s*([\w.]+)\.(Route|With|Group|NewRoute)\(")
# chi's Handle is methodless; /metrics counts as GET only behind this guard.
METRICS_GUARD = re.compile(r"\bhttpmw\.MethodGuard\(\s*http\.MethodGet\s*,\s*http\.MethodHead\s*\)")
NAMED_PATH = re.compile(r'^(\w+)(?:\s*\+\s*"([^"\\]*)")?$')
CLOSURE = re.compile(r"^func\s*\(\s*(\w+)")
KEY_LINE = re.compile(r"^\s*[^\s#-][^:]*:(\s|$)")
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


def argument_spans(text, opening):
    """[(start, end)] of the top-level arguments of the list whose '(' is text[opening]."""
    spans, start, depth, index = [], opening + 1, 0, opening + 1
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
            spans.append((start, index))
            start = index + 1
        index += 1
    spans.append((start, index))
    return spans


def arguments(text, opening):
    """The top-level arguments of the list whose '(' is text[opening], stripped."""
    return [text[start:end].strip() for start, end in argument_spans(text, opening)
            if text[start:end].strip()]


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


def closing_paren(text, opening):
    """Index of the ')' that matches the '(' at text[opening]."""
    depth = 0
    for index in range(opening, len(text)):
        if text[index] == "(":
            depth += 1
        elif text[index] == ")":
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
    """(start, end) of the innermost block that contains text[offset], or None."""
    depth = 0
    for index in range(offset - 1, -1, -1):
        if text[index] == "}":
            depth += 1
        elif text[index] == "{" and not depth:
            return index, closing_brace(text, index)
        elif text[index] == "{":
            depth -= 1
    return None


def function_body(text, start):
    """(opening, end) of the body of the function whose signature starts at
    text[start]. The opening brace is the first one outside the signature
    parentheses whose closing brace ends the function, not a type."""
    depth = 0
    for index in range(start, len(text)):
        if text[index] == "(":
            depth += 1
        elif text[index] == ")":
            depth -= 1
        elif text[index] == "{" and not depth:
            end = closing_brace(text, index)
            if not text[end:] or re.match(r"\s*(\n|[),}])", text[end:]):
                return index, end
    return None


def receiver(code, dot):
    """(base name, chain start) of the `name.part(...).part` chain that ends at
    code[dot]; the base is None when the chain does not begin with a name."""
    index, base = dot, None
    while True:
        index = len(code[:index].rstrip())
        if code[index - 1:index] == ")":
            index = len(code[:opening_paren(code, index)].rstrip())
        name = re.search(r"[A-Za-z_]\w*$", code[:index])
        if not name:
            return base, index
        base, index = name[0], name.start()
        index = len(code[:index].rstrip())
        if code[index - 1:index] != ".":
            return base, index
        index -= 1


def declaration_bindings(code):
    """(name, declaration, scope start, scope end) of the names that short, var,
    const and type declarations bind: each lasts to the end of its innermost block."""
    declarations = [(match.start(1), re.findall(r"\w+", match[1])) for match in SHORT.finditer(code)]
    declarations += [(match.start(1), [match[1]]) for match in VAR.finditer(code)]
    for match in GROUPED.finditer(code):
        end = closing_paren(code, match.end() - 1)
        names = re.finditer(r"(?m)^\s*([A-Za-z_]\w*)", code[match.end():end])
        declarations += [(match.end() + name.start(1), [name[1]]) for name in names]
    found = []
    for position, names in declarations:
        block = enclosing_block(code, position)
        if block:
            found += [(name, position, block[0], block[1]) for name in names]
    return found


def parameter_bindings(code):
    """(name, declaration, scope start, scope end) of the names that function
    parameters and results bind: each lasts over the function body."""
    found = []
    for match in PARAM_LIST.finditer(code):
        after = closing_paren(code, match.end() - 1) + 1
        after += len(code[after:]) - len(code[after:].lstrip())
        openings = [match.end() - 1]
        if code[after:after + 1] == "(":
            openings.append(after)
            after = closing_paren(code, after) + 1
        body = function_body(code, match.start())
        if body is None or code[after:body[0]].strip():
            continue
        opening, end = body
        for start, _ in [span for opening_ in openings for span in argument_spans(code, opening_)]:
            name = re.match(r"\s*(\w+)", code[start:])
            if name:
                found.append((name[1], start + name.start(1), opening, end))
    return found


def bound_names(code):
    """The names bound in `code`; each can shadow a const of the same name."""
    return {name for name, *_ in declaration_bindings(code) + parameter_bindings(code)}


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
        self.own = {}
        for pattern in (ROUTER_TYPE, NEW_ROUTER):
            for match in pattern.finditer(self.code):
                self.own.setdefault(match[1], set()).add(match.start(1))
        self.derived = {}
        for match in ROUTER_VALUE.finditer(self.code):
            args = arguments(self.plain, match.end() - 1)
            pattern = args[0] if match[2] == "Route" and args else None
            self.derived[match[1]] = (match[2].split(".")[0], pattern, match.start(1))
            self.own.setdefault(match[1], set()).add(match.start(1))
        self.bindings = declaration_bindings(self.code) + parameter_bindings(self.code)
        self.routers = set(self.own)
        self.mounts, self.groups, self.issues = {}, [], []
        self.shared_consts, self.local_consts = [], []
        self.collect_consts()

    def collect_consts(self):
        """File the const declarations: one inside a function is visible only inside
        its innermost block; the others are offered to the package."""
        ranges = []
        for func in FUNC.finditer(self.code):
            body = function_body(self.code, func.start())
            if body is None:
                raise ValueError(f"unterminated function at offset {func.start()}")
            ranges.append((func.start(), body[1]))
        for const in CONST.finditer(self.code):
            value = self.plain[const.start(2):const.end(2)]
            inside = next((f for f in ranges if f[0] <= const.start() < f[1]), None)
            if inside is None:
                self.shared_consts.append((const[1], value))
                continue
            start, end = enclosing_block(self.code, const.start())
            self.local_consts.append((const[1], value, const.start(), end, bound_names(self.code[start:end])))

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

    def shadowed(self, name, offset):
        """Whether a binding other than the router's own declaration is in scope
        at `offset`."""
        return any(bound == name and position not in self.own.get(name, ()) and start <= offset < end
                   for bound, position, start, end in self.bindings)

    def collect_groups(self):
        """Record each `router.Route("/prefix", func(param chi.Router) {` closure."""
        for match in GROUP.finditer(self.code):
            spans = argument_spans(self.plain, match.end() - 1)
            args = [self.plain[start:end].strip() for start, end in spans]
            closure = CLOSURE.match(args[1]) if len(args) == 2 else None
            if not closure:
                self.issues.append((self.line(match.start()), "route group has an unrecognized shape"))
                continue
            body = self.code.index("{", spans[1][0])
            base, _ = receiver(self.code, match.start())
            self.groups.append((closure[1], args[0], base, match.start(), body, closing_brace(self.code, body) - 1))
            self.routers.add(closure[1])
            declared = spans[1][0] + re.match(r"\s*(\w+)", self.code[spans[1][0]:]).start(1)
            self.own.setdefault(closure[1], set()).add(declared)

    def collect_mounts(self):
        """Resolve every `router.Mount("/prefix", name)`. A router mounted before the
        router that mounts it needs an earlier pass to be known."""
        calls = list(MOUNT.finditer(self.code))
        for _ in range(max(len(calls) - 1, 0)):
            self.resolve_mounts(calls, report=False)
        self.resolve_mounts(calls, report=True)

    def resolve_mounts(self, calls, report):
        seen = {}
        for match in calls:
            path, name = self.mounted_path(match.start(), arguments(self.plain, match.end() - 1))
            if path is None:
                if report:
                    self.issues.append((self.line(match.start()), "mount has an unrecognized shape or an unresolvable prefix"))
                continue
            self.routers.add(name)
            seen.setdefault(name, (self.line(match.start()), set()))[1].add(path)
            self.mounts[name] = path
        if report:
            self.issues += [(first, f"router name {name} is mounted at two paths")
                            for name, (first, paths) in seen.items() if len(paths) > 1]

    def mounted_path(self, offset, args):
        """(mounted path, router name) of a Mount call, or (None, name)."""
        if len(args) != 2 or not re.fullmatch(r"\w+", args[1]):
            return None, None
        base, _ = receiver(self.code, offset)
        path, _ = self.mounted_on(base, offset, args[0], (), "mount prefix cannot be resolved")
        return path, args[1]

    def prefix(self, name, offset, seen=()):
        """(mounted path, reason) of the router `name` at `offset`."""
        groups = [g for g in self.groups if g[0] == name and g[4] < offset < g[5]]
        if len(groups) > 1 or name in seen:
            return None, f"router name {name} is bound twice"
        if groups:
            _, expression, base, at, _, _ = groups[0]
            return self.mounted_on(base, at, expression, seen + (name,), "route group prefix cannot be resolved")
        derived = self.derived.get(name)
        if derived and derived[2] < offset:
            return self.mounted_on(derived[0], derived[2], derived[1], seen + (name,), "router prefix cannot be resolved")
        return self.mounts.get(name, ""), None

    def mounted_on(self, base, at, expression, seen, reason):
        """(path, reason) of a router prefix: the prefix of `base` at `at`, then the
        pattern `expression` when the router has one."""
        outer, why = self.prefix(base, at, seen)
        if outer is None:
            return None, reason
        if expression is None:
            return outer, None
        inner = self.resolve(expression, at)
        if inner is None or not inner.startswith("/"):
            return None, reason
        return join(outer, inner), None

    def unrouted(self, base, expression):
        """A registration-arity call on something the file does not declare as a router
        is request or store access only when its first argument cannot carry a route
        pattern: no literal in it and not a bare name."""
        if re.search(r'["`]', expression) or NAMED_PATH.fullmatch(expression):
            return f"receiver {base} is not declared as a router"
        return NOT_A_ROUTE

    def method(self, verb, method, chain):
        """(HTTP method, reason) of a registration verb."""
        if verb in ("Method", "MethodFunc"):
            method = METHOD_CONSTS.get(method)
        elif verb in METHODLESS:
            method = "GET" if METRICS_GUARD.search(chain) else None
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
        if self.shadowed(base, match.start()):
            return f"receiver {base} is shadowed here"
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
    """(indent, key, value) of a `key: value` line; a value that is only a comment
    counts as empty."""
    match = re.match(r"^(\s*)([^\s#][^:]*?):(.*)$", line)
    if not match:
        raise ValueError(f"unreadable line in admin.openapi.yaml paths: {line.strip()!r}")
    value = match[3].strip()
    return len(match[1]), match[2].strip(), "" if not value or value.startswith("#") else value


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
    """[(path, [lines under it])]: every path key of the `paths:` mapping sits at one
    indent and opens a block-style path item."""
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
        _, name, value = mapping_key(line)
        if not name.startswith("/"):
            raise ValueError(f"unexpected path key in admin.openapi.yaml: {line.strip()!r}")
        if value:
            raise ValueError(f"path item in flow style is not supported in admin.openapi.yaml: {name}")
        items.append((name, []))
    return items


def refuse_nested(line, path):
    """Refuse an operation or path key indented under another one: it would be lost."""
    key = re.match(r"^\s*(\S+?)\s*:\s*(.*)$", line)
    if not key:
        return
    value = key[2].strip()
    if key[1].startswith("/") or key[1] in HTTP_METHODS and (not value or value[0] in "{#"):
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
        if not value and (indent_of(following) <= key_indent or not KEY_LINE.match(following)):
            raise ValueError(f"operation {name.upper()} {path} does not open a mapping in admin.openapi.yaml")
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
    rebinds = document.get("rebinds", []) if isinstance(document, dict) else None
    if not isinstance(rebinds, list) or not all(isinstance(rebind, dict) for rebind in rebinds):
        raise ValueError("the inventory must be a JSON object whose `rebinds` is an array of objects")
    return typed_records([array(document, "capabilities")] + [array(rebind, "added") for rebind in rebinds])


def typed_records(groups):
    """The records of the inventory groups; each needs a string method, path and state."""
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
    undocumented = sorted(set(registered) - documented)
    return {
        "route_registration_sites": len(sites),
        "unique_method_path_pairs": len(registered),
        "methods": dict(sorted(Counter(site["method"] for site in sites).items())),
        "openapi_operations": len(operations),
        "openapi_paths": len({path for _, path in operations}),
        "registered_absent_from_inventory": sorted((registered - inventoried).elements()),
        "inventory_absent_from_source": sorted((inventoried - registered).elements()),
        "registered_not_in_openapi": undocumented,
        "guard_pack_routes_not_in_openapi": [
            (method, path) for method, path in undocumented
            if path == GUARD_PACK_PATH or path.startswith(GUARD_PACK_PATH + "/")
        ],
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
                        help="fail on inventory drift, unmounted operations or undocumented guard-pack routes")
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
