#!/usr/bin/env python3
"""Check source declarations for image pins, runtime USER, inline credentials and ports.

A USER name is not a verified image UID. A declared build output is not proof
that Compose will build rather than pull it. No deployment environment is read.
"""
from __future__ import annotations

import argparse
import os
import re
import shlex
import sys
from pathlib import Path

try:
    import yaml
except ImportError:
    if __name__ != "__main__":
        raise
    print("scanner error: PyYAML is required", file=sys.stderr)
    sys.exit(2)

ROOT = Path(__file__).resolve().parents[2]
SECRET_KEY = re.compile(r"(?:api[_-]?key|secret|password|token|private[_-]?key)$", re.I)
SECRET_LITERAL = re.compile(r"[A-Za-z0-9_./-]{16,}")
POLICY_LOCAL = re.compile(r"^#\s*policy-local-images:\s*(.+)$")
DOCKER_OPS = frozenset("ADD ARG CMD COPY ENTRYPOINT ENV EXPOSE FROM HEALTHCHECK LABEL "
                       "MAINTAINER ONBUILD RUN SHELL STOPSIGNAL USER VOLUME WORKDIR".split())
DIRECTIVE = re.compile(r"\s*#\s*(escape|syntax|check)\s*=\s*(\S.*)", re.I)
SHELL_FRAGMENT = re.compile(r'''\\.|'[^']*'|"(?:\\.|[^"\\])*"|(<<)''')
VARIABLE = re.compile(r"\$\$|\$[A-Za-z_][A-Za-z0-9_]*|\$\{[A-Za-z_][A-Za-z0-9_]*"
                      r"(?::?([-+?])([^{}]*))?\}")


def relpath(path: Path) -> str:
    """Repo-relative display path; fixture paths outside the repo stay absolute."""
    try:
        return str(path.relative_to(ROOT))
    except ValueError:
        return str(path)


def variable_literal(match):
    # Consume $$ as a single token, without re-interpreting its literal dollar.
    if match[0] == "$$":
        return "$"
    if match[1] in ("-", "+"):
        return source_value(match[2])
    # An unresolved value is neither a literal credential nor a known port.
    return "?"


def source_value(value):
    return VARIABLE.sub(variable_literal, value) if isinstance(value, str) else value


def secret_assignment(key, value):
    if not SECRET_KEY.search(key):
        return False
    # A variable name isn't a credential; a literal interpolation default can be.
    return bool(SECRET_LITERAL.search(source_value(value)))


def unpinned(image):
    name, _, digest = image.partition("@")
    _, colon, tag = name.rsplit("/", 1)[-1].partition(":")
    if tag == "latest":
        return True
    if "@" in image:
        return not re.fullmatch(r"sha256:[0-9a-fA-F]{64}", digest)
    return not colon or not re.fullmatch(r"[\w][\w.-]{0,127}", tag, re.ASCII)


def instruction_lines(text):
    header = True
    for n, raw in enumerate(text.splitlines(), 1):
        line = raw.rstrip()
        directive = DIRECTIVE.fullmatch(line) if header else None
        if directive:
            if directive[1].lower() == "escape" and directive[2] != "\\":
                raise ValueError(f"line {n}: unsupported Dockerfile escape directive")
            if directive[1].lower() == "syntax" and not re.fullmatch(r"docker/dockerfile:1(?:\.\d+)*", directive[2]):
                raise ValueError(f"line {n}: unsupported Dockerfile syntax directive")
            continue
        header = False
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        yield n, line


def instructions(text):
    pending = ""
    start = None
    for n, line in instruction_lines(text):
        if start is None:
            start = n
        if line.endswith("\\"):
            pending += line[:-1]
            continue
        words = (pending + line).split(None, 1)
        if len(words) != 2 or words[0].upper() not in DOCKER_OPS:
            raise ValueError(f"line {start}: invalid Dockerfile instruction")
        yield start, words[0].upper(), words[1]
        pending, start = "", None
    if start is not None:
        raise ValueError(f"line {start}: unfinished Dockerfile continuation")


def base_stage(args):
    words = args.split(" #", 1)[0].split()
    if words and words[0].startswith("--platform="):
        words.pop(0)
    if len(words) == 1:
        return words[0], None
    if (len(words) == 3 and words[1].upper() == "AS"
            and re.fullmatch(r"[a-z][a-z0-9_.-]*", words[2], re.I | re.ASCII)):
        return words[0], words[2].lower()
    raise ValueError("invalid FROM instruction")


def nonroot(args):
    if not re.fullmatch(r"(?:[+]\d+|[\w.-]+)(?::(?:[+]\d+|[\w.-]+))?", args, re.ASCII):
        return False
    user = args.partition(":")[0]
    return user.lower() != "root" and not re.fullmatch(r"[+-]?0+", user)


def env_pairs(args):
    words = shlex.split(args)
    if not words:
        raise ValueError("empty ENV instruction")
    if "=" not in words[0]:
        if len(words) < 2:
            raise ValueError("missing ENV value")
        return [(words[0], " ".join(words[1:]))]
    if any("=" not in word for word in words):
        raise ValueError("invalid ENV assignment")
    return [word.split("=", 1) for word in words]


def image_sources(op, args):
    if op == "FROM":
        return [base_stage(args)[0]]
    if op not in ("COPY", "RUN", "ADD"):
        return []
    if any(fragment[1] for fragment in SHELL_FRAGMENT.finditer(args)):
        raise ValueError("unsupported Dockerfile heredoc")
    sources = []
    for option in args.split():
        if not option.startswith("--"):
            break
        sources.extend(re.findall(r"(?:^--from=|^--mount=from=|,from=)([^,]+)", option, re.I))
    return sources


def local_source(op, source, stages, index):
    if source.lower() in stages:
        return True
    # Only previous stages are available to an indexed copy or mount.
    return op != "FROM" and re.fullmatch(r"[0-9]+", source) and int(source) < index


def check_dockerfile(path: Path):
    issues = []
    path_label = relpath(path)
    stages = {"scratch": False}
    index = -1
    alias = None
    user = False
    for n, op, args in instructions(path.read_text(encoding="utf-8")):
        if index < 0 and op not in ("ARG", "FROM"):
            raise ValueError(f"{op} before FROM")
        issues.extend(docker_line_issues(n, op, args, stages, index, path_label))
        if op == "FROM":
            image, alias = base_stage(args)
            user = stages.get(image.lower(), False)
            index += 1
        elif op == "USER":
            user = nonroot(args)
        if alias:
            stages[alias] = user
    if index < 0:
        raise ValueError("missing FROM instruction")
    if not user:
        issues.append(f"{path_label}: no non-root USER declared")
    return issues


def docker_line_issues(n, op, args, stages, index, path):
    issues = []
    if op == "ONBUILD":
        raise ValueError("unsupported ONBUILD instruction")
    for source in image_sources(op, args):
        if not local_source(op, source, stages, index) and unpinned(source):
            issues.append(f"{path}:{n} image not pinned ({source})")
    if op == "ENV" and any(secret_assignment(k, v) for k, v in env_pairs(args)):
        issues.append(f"{path}:{n} ENV carries an inline secret-shaped value")
    return issues


class PlainNumberOrBool(str):
    """Preserve scalar spelling for ports and environment, not string-only fields."""


class ComposeLoader(yaml.BaseLoader):

    def construct_object(self, node, deep=False):
        if node.tag == "tag:yaml.org,2002:null":
            return None
        if node.tag == "compose:plain-scalar":
            return PlainNumberOrBool(self.construct_scalar(node))
        if node.tag not in ("tag:yaml.org,2002:str", "tag:yaml.org,2002:map", "tag:yaml.org,2002:seq"):
            raise ValueError("unsupported YAML tag")
        return super().construct_object(node, deep)

    def construct_mapping(self, node, deep=False):
        result = super().construct_mapping(node, deep)
        if len(result) != len(node.value):
            raise ValueError("duplicate YAML key")
        if "<<" in result:
            raise ValueError("unsupported YAML merge key")
        return result


ComposeLoader.add_implicit_resolver("tag:yaml.org,2002:null", re.compile(r"^(?:null|Null|NULL|~|)$"), None)
ComposeLoader.add_implicit_resolver("compose:plain-scalar", re.compile(
    r"^(?:true|false|[-+]?(?:0x[0-9a-f]+|0o[0-7]+|(?:\d+\.?\d*|\.\d+)(?:e[-+]?\d+)?))$", re.I), None)


def compose_services(text):
    try:
        document = yaml.load(text, Loader=ComposeLoader)
    except yaml.YAMLError as exc:
        # Parser messages can quote source lines containing credentials.
        raise ValueError("invalid or multi-document Compose YAML") from exc
    if isinstance(document, dict) and "include" in document:
        raise ValueError("unsupported Compose include")
    services = document.get("services") if isinstance(document, dict) else None
    if not isinstance(services, dict) or not services:
        raise ValueError("expected nonempty services mapping")
    return services


def local_images(text, services):
    # Only header comments are directives, never lines inside a YAML scalar.
    # Example: # policy-local-images: mirror/app, mirror/worker
    local = set()
    for line in text.splitlines():
        if line.strip() and not line.lstrip().startswith("#"):
            break
        directive = POLICY_LOCAL.fullmatch(line.strip())
        if directive:
            local.update(n + ":latest" for n in re.findall(r"[^,\s]+", directive[1]))
    for service in services.values():
        image = build_output(service)
        if image:
            local.add(image)
    return local


def nonempty_string(value):
    return type(value) is str and bool(value.strip())


def build_args(args):
    if isinstance(args, list):
        return all(nonempty_string(arg) for arg in args)
    return isinstance(args, dict) and all(nonempty_string(k) and not isinstance(v, (dict, list)) for k, v in args.items())


def valid_build(build):
    if not isinstance(build, dict):
        return nonempty_string(build)
    # Other build options need separate validation before granting an exemption.
    if not build or build.keys() - {"context", "dockerfile", "target", "args"}:
        return False
    if not all(nonempty_string(build[k]) for k in build.keys() - {"args"}):
        return False
    return build_args(build.get("args", {}))


def build_output(service):
    if not isinstance(service, dict):
        raise ValueError("expected service mapping")
    if "extends" in service:
        raise ValueError("unsupported Compose extends")
    image = service.get("image")
    if "image" in service and not nonempty_string(image):
        raise ValueError("expected image string")
    if "build" in service:
        if not valid_build(service["build"]):
            raise ValueError("expected build context or mapping")
        return image
    if not image:
        raise ValueError("service requires image or build")
    return None


def environment_pairs(environment):
    if isinstance(environment, list):
        if not all(isinstance(v, str) for v in environment):
            raise ValueError("expected environment assignments")
        return [(v.partition("=")[0], v.partition("=")[2]) for v in environment]
    if isinstance(environment, dict) and all(isinstance(k, str) and not isinstance(v, (dict, list))
                                             for k, v in environment.items()):
        return [(k, str(v)) for k, v in environment.items()]
    raise ValueError("expected environment mapping or list")


def port_number(value):
    if not isinstance(value, str):
        return False
    numbers = value.split("-")
    if not all(re.fullmatch(r"[0-9]{1,5}", n) for n in numbers):
        return False
    return len(numbers) <= 2 and 0 < int(numbers[0]) <= int(numbers[-1]) <= 65535


def published(port):
    if isinstance(port, dict):
        if not port_number(source_value(port.get("target"))):
            raise ValueError("port mapping requires target")
        return port_number(source_value(port.get("published")))
    if not isinstance(port, str):
        raise ValueError("expected port string or mapping")
    # A colon inside a variable default or IPv6 address is not a port separator.
    normalized = source_value(port)
    parts = normalized.split("/", 1)[0].rsplit(":", 2)
    return len(parts) >= 2 and port_number(parts[-2]) and port_number(parts[-1])


def check_compose(path: Path):
    text = path.read_text(encoding="utf-8")
    services = compose_services(text)
    local = local_images(text, services)
    issues = []
    for name, service in services.items():
        where = f"{relpath(path)}:services.{name}"
        image = service.get("image")
        if image and image not in local and unpinned(image):
            issues.append(f"{where}.image third-party image not pinned ({image})")
        for key, value in environment_pairs(service.get("environment", {})):
            if secret_assignment(key, value):
                issues.append(f"{where}.environment inline secret-shaped value")
        ports = service.get("ports", [])
        if not isinstance(ports, list):
            raise ValueError("expected ports list")
        for port in ports:
            if not published(port):
                issues.append(f"{where}.ports port published without an explicit host bind")
    return issues


def walk_error(error):
    raise error


def inputs(root):
    if any(p.is_symlink() for p in (root, *root.parents)):
        raise ValueError("scan root traverses a symlink")
    for directory, dirs, files in os.walk(root, onerror=walk_error):
        dirs[:] = sorted(d for d in dirs if d not in ("node_modules", ".git"))
        for name in dirs:
            if Path(directory, name).is_symlink():
                raise ValueError(f"directory is a symlink: {name}")
        for filename in sorted(files + dirs):
            path = Path(directory, filename)
            check = input_check(path.relative_to(root))
            if check:
                yield path, check


def input_check(path):
    if path.name.startswith("Dockerfile") and "build" not in path.parts[:-1]:
        return check_dockerfile
    if path.name.startswith("docker-compose") and path.suffix in (".yml", ".yaml"):
        return check_compose
    return None


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=ROOT)
    root = parser.parse_args().root
    issues = []
    path = root
    try:
        artifacts = list(inputs(root))
        if not artifacts:
            raise ValueError("no Dockerfile or Compose inputs found")
        for path, check in artifacts:
            if path.is_symlink():
                raise ValueError("input is a symlink")
            if not path.is_file():
                raise ValueError("input is not a regular file")
            issues.extend(check(path))
    except (OSError, ValueError, RecursionError) as exc:
        print(f"scanner error: {relpath(path)}: {exc}", file=sys.stderr)
        return 2
    print(f"container/config policy: {len(issues)} issue(s)")
    for issue in issues:
        print(f"  {issue}")
    return 1 if issues else 0


if __name__ == "__main__":
    sys.exit(main())
