#!/usr/bin/env python3
"""Recount admin route registrations and OpenAPI operations against the capability inventory.

Usage: capability_inventory.py [--root DIR] [--sites] [--check]

The counts and the differences are printed as JSON. --check exits 1 when the
inventory and the source disagree or a registration cannot be resolved, and 2
when an input is missing or has an unexpected shape. A call shaped like a chi
registration whose path is neither a literal nor a const is listed under
"unresolved" instead of being dropped. services/admin/handlers/routes_inventory_test.go
walks the router built without a database; this static count also sees the
routes that mount only with one. Dashboard client calls are not read.
"""
import argparse
import json
import re
import sys
from collections import ChainMap, Counter
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
HANDLERS = "services/admin/handlers"
OPENAPI = "docs/api/admin.openapi.yaml"
INVENTORY = "docs/ui-capability-matrix.json"
HTTP_METHODS = ("get", "post", "put", "patch", "delete", "head", "options")
METHOD_CONSTS = {f"http.Method{name}": name.upper() for name in
                 ("Get", "Post", "Put", "Patch", "Delete", "Head", "Options")}
PATH_ITEM_KEYS = ("$ref", "summary", "description", "servers", "parameters")
# Differences that fail --check. A registered but undocumented route is an
# accepted `partial` state of the inventory.
CHECKED = ("unresolved", "registered_absent_from_inventory",
           "inventory_absent_from_source", "openapi_not_registered")

# A route call: receiver, optional middleware groups such as r.With(a, b), verb.
CALL = re.compile(r"(\w+)((?:\.\w+\((?:[^()]|\([^()]*\))*\))*)\.(Get|Post|Put|Patch|Delete|Method|Handle)\(")
CONST = re.compile(r'^\s*const\s+(\w+)\s*=\s*"(/[^"]*)"$', re.M)
MOUNT = re.compile(r'\w+\.Mount\("([^"]*)",\s*(\w+)\)')
GROUP = re.compile(r'\w+\.Route\((\w+|"[^"]*"),\s*func\((\w+)')
NAMED_PATH = re.compile(r'^(\w+)(?: ?\+ ?"([^"]*)")?$')
OPERATION = re.compile(r"^    (\w+):")
NOT_A_ROUTE = object()


def quoted_end(text, index):
    """Index after the string or rune literal that starts at text[index]."""
    quote = text[index]
    index += 1
    while text[index] != quote:
        index += 2 if text[index] == "\\" else 1
    return index + 1


def comment_end(text, index):
    """Index after the comment that starts at text[index]."""
    if text[index:index + 2] == "//":
        return text.index("\n", index)
    return text.index("*/", index) + 2


def without_comments(text):
    """The source with comments blanked, keeping every line and string literal."""
    out, index = [], 0
    while index < len(text):
        if text[index] in "\"'`":
            end = quoted_end(text, index)
        elif text[index:index + 2] in ("//", "/*"):
            end = comment_end(text, index)
            out.append(" " * (end - index))
            index = end
            continue
        else:
            end = index + 1
        out.append(text[index:end])
        index = end
    return "".join(out)


def arguments(text, opening):
    """Top-level arguments of the call whose '(' is text[opening]; text has no comments."""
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


def resolve_path(expression, consts):
    """The path of a literal, a const or a const with a "suffix"; None otherwise."""
    if expression.startswith('"'):
        literal = re.fullmatch(r'"([^"]*)"', expression)
        return literal[1] if literal else None
    named = NAMED_PATH.fullmatch(expression)
    if not named:
        return None
    value = consts.get(named[1])
    return None if value is None else value + (named[2] or "")


def package_consts(texts):
    """Const paths whose name has one value in the whole package. A const declared
    with two values resolves only inside the files that declare it."""

    values = {}
    for text in texts:
        for name, value in CONST.findall(text):
            values.setdefault(name, set()).add(value)
    return {name: next(iter(found)) for name, found in values.items() if len(found) == 1}


def mount_prefixes(lines, consts):
    """({router name: mounted path}, [(line number, reason)]) of one file."""
    prefixes, issues = {}, []

    def bind(name, prefix, number):
        if prefix is None:
            issues.append((number, "route group prefix cannot be resolved"))
        elif prefixes.setdefault(name, prefix) != prefix:
            issues.append((number, f"router name {name} is mounted at two paths"))

    for number, line in enumerate(lines, 1):
        mount, group = MOUNT.search(line), GROUP.search(line)
        if ".Mount(" in line and not mount or ".Route(" in line and not group:
            issues.append((number, "mount or route group has an unrecognized shape"))
        if mount:
            bind(mount[2], mount[1], number)
        if group:
            bind(group[2], resolve_path(group[1], consts), number)
    return prefixes, issues


def call_shape(verb, args):
    """(HTTP method, path expression) of a call with a chi registration's arity, else None."""
    if verb == "Method" and len(args) == 3:
        return METHOD_CONSTS.get(args[0]), args[1]
    if verb != "Method" and len(args) == 2:
        # chi's Handle is methodless; the inventory counts the GET/HEAD-guarded
        # /metrics handler as GET.
        return ("GET" if verb == "Handle" else verb.upper()), args[0]
    return None


def route_call(verb, args, consts):
    """(method, path) of a registration, NOT_A_ROUTE for request or store access,
    or None when a registration's method or path cannot be resolved.

    A chi pattern is a string, so a call whose first argument is the request
    context (`r.Context()`) is a store access whatever its arity.
    """
    shape = call_shape(verb, args)
    if shape is None:
        return NOT_A_ROUTE
    method, expression = shape
    if expression.endswith(".Context()"):
        return NOT_A_ROUTE
    path = resolve_path(expression, consts)
    if method is None or path is None:
        return None
    return (method, path) if path.startswith("/") else NOT_A_ROUTE


def file_registrations(name, text, shared):
    """([site], [unresolved call]) of one handler file; text has no comments."""
    consts = ChainMap(dict(CONST.findall(text)), shared)
    prefixes, issues = mount_prefixes(text.splitlines(), consts)
    unresolved = [{"file": name, "line": number, "reason": reason} for number, reason in issues]
    sites = []
    for match in CALL.finditer(text):
        route = route_call(match[3], arguments(text, match.end() - 1), consts)
        entry = {"file": name, "line": text.count("\n", 0, match.start()) + 1}
        if route is None:
            unresolved.append(entry | {"reason": "registration method or path cannot be resolved"})
        elif route is not NOT_A_ROUTE:
            sites.append(entry | {"method": route[0], "path": prefixes.get(match[1], "") + route[1]})
    return sites, unresolved


def registrations(root):
    """Every registration site of the admin handlers, and the calls left unresolved."""
    files = sorted(path for path in (root / HANDLERS).glob("*.go") if not path.name.endswith("_test.go"))
    if not files:
        raise ValueError(f"no handler files under {root / HANDLERS}")
    texts = {path.name: without_comments(path.read_text(encoding="utf-8")) for path in files}
    shared = package_consts(texts.values())
    sites, unresolved = [], []
    for name, text in texts.items():
        found, unknown = file_registrations(name, text, shared)
        sites += found
        unresolved += unknown
    return sites, unresolved


def path_block(text):
    """Lines of the top-level `paths:` mapping."""
    lines = text.splitlines()
    if lines.count("paths:") != 1:
        raise ValueError("admin.openapi.yaml needs exactly one top-level `paths:` key")
    block = []
    for line in lines[lines.index("paths:") + 1:]:
        if line and not line.startswith(" "):
            break
        block.append(line)
    return block


def path_key(line):
    """The path template of a line that opens a path item."""
    key = re.fullmatch(r"(/[^:]*):\s*(#.*)?", line.strip())
    if not key:
        raise ValueError(f"unexpected path key in admin.openapi.yaml: {line.strip()!r}")
    return key[1]


def operation(line, path):
    """(method, path) when the line opens an operation, else None."""
    key = OPERATION.match(line)
    name = key[1] if key else ""
    if name in HTTP_METHODS and path is not None:
        return name.upper(), path
    if name not in PATH_ITEM_KEYS:
        raise ValueError(f"unexpected key under a path in admin.openapi.yaml: {line.strip()!r}")
    return None


def openapi_operations(text):
    """(method, path) of each operation in the `paths:` mapping."""
    operations, path = [], None
    for line in path_block(text):
        if line.lstrip().startswith("#"):
            continue
        if line[:2] == "  " and line[2] != " ":
            path = path_key(line)
        elif line[:4] == "    " and line[4] != " ":
            found = operation(line, path)
            if found:
                operations.append(found)
    return operations


def inventory_records(root):
    """Records of the inventory that claim an admin registration."""
    document = json.loads((root / INVENTORY).read_text(encoding="utf-8"))
    records = list(document["capabilities"])
    for rebind in document.get("rebinds", []):
        records += rebind["added"]
    return [record for record in records if record["state"] != "unavailable"], len(records)


def differences(sites, operations, records):
    registered = Counter((site["method"], site["path"]) for site in sites)
    inventoried = Counter((record["method"], record["path"]) for record in records)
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
    records, count = inventory_records(root)
    report = differences(sites, operations, records)
    report["inventory_records"] = count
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
