"""Check the clean-install contract before creating or removing any Docker resources."""
from pathlib import Path
import re
import sys


def inventory(directory):
    files = {}
    for path in directory.glob("*.sql"):
        match = re.fullmatch(r"([0-9]{4})_([a-z0-9_]+)\.(up|down)\.sql", path.name)
        if not match or not path.is_file() or path.is_symlink():
            raise ValueError(f"invalid migration: {path}")
        key = match[1], match[3]
        if key in files:
            raise ValueError(f"duplicate migration: {path}")
        files[key] = path
    return files


def check_schema(root, head, versions):
    if not versions or versions[-1] != f"{head:04d}" or "0023" in versions:
        raise ValueError("inconsistent quickstart schema pin")
    source = inventory(root / "migrations")
    embedded = inventory(root / "pkg/migrate/migrations")
    expected = [(v, direction) for v in versions for direction in ("down", "up")]
    if sorted(source) != expected or sorted(embedded) != expected:
        raise ValueError(f"migration set differs from pinned schema {head}")
    check_pairs(source, embedded, versions)


def check_pairs(source, embedded, versions):
    for version in versions:
        up = source[version, "up"]
        if up.name.removesuffix(".up.sql") != source[version, "down"].name.removesuffix(".down.sql"):
            raise ValueError(f"unpaired migration: {version}")
    for key, path in source.items():
        mirror = embedded[key]
        if mirror.name != path.name or mirror.read_bytes() != path.read_bytes():
            raise ValueError(f"migration mirror mismatch: {path.name}")


if __name__ == "__main__":
    try:
        check_schema(Path(__file__).resolve().parents[2], int(sys.argv[1]), sys.argv[2].split())
    except (IndexError, OSError, ValueError) as exc:
        sys.exit(f"Schema preflight failed: {exc}")
    print(f"Schema preflight passed for pinned head {sys.argv[1]}")
