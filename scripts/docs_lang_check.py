#!/usr/bin/env python3
"""Docs language gate: the public English documentation must not contain
Cyrillic. Scans Markdown and MDX under docs/ (case-insensitive suffixes), plus
README.md, SECURITY.md and CONTRIBUTING.md. Rejects all code points in the six
Unicode 17.0 Cyrillic blocks, plus Cyrillic phonetic letters and combining
half marks outside those blocks.

Internal planning/work-record docs (docs/plans/**) follow the same rule as
standards/, skills/ and AGENTS.md: they are internal, not translated, and are
not scanned for text. Symlinks anywhere under docs/ are errors.

False positives are widened through the allowlist file
(scripts/docs_lang_allowlist.txt), never by disabling the gate. Each line of
the allowlist exempts exactly one line of one file:

    <repo-relative-path>:<sha256-of-line-content, first 16 hex chars>

Blank lines and #-comments are ignored. The checker prints the ready-to-paste
entry for every finding.
"""
import argparse
import hashlib
import re
import stat
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
ALLOWLIST = Path("scripts/docs_lang_allowlist.txt")

CYRILLIC = re.compile(
    r"[\u0400-\u04ff\u0500-\u052f\u2de0-\u2dff\ua640-\ua69f"
    r"\u1c80-\u1c8f\U0001e030-\U0001e08f\u1d2b\u1d78\ufe2e-\ufe2f]"
)
ENTRY = re.compile(r"([^:\\\x00-\x1f\x7f]+):[0-9a-f]{16}")

SCAN_FILES = ("README.md", "SECURITY.md", "CONTRIBUTING.md")
SCAN_SUFFIXES = (".md", ".mdx")


def checked_mode(path):
    mode = path.lstat().st_mode
    if stat.S_ISLNK(mode):
        raise ValueError(f"{path}: symlink not allowed")
    return mode


def docs_targets(docs):
    pending = [docs]
    excluded = docs / "plans"
    while pending:
        for path in pending.pop().iterdir():
            mode = checked_mode(path)
            if stat.S_ISDIR(mode):
                pending.append(path)
                continue
            if excluded in path.parents or path.suffix.lower() not in SCAN_SUFFIXES:
                continue
            if not stat.S_ISREG(mode):
                raise ValueError(f"{path}: not a regular file")
            yield path


def scan_targets(root):
    targets = []
    for name in (*SCAN_FILES, "docs"):
        path = root / name
        try:
            mode = checked_mode(path)
        except FileNotFoundError:
            continue
        if name == "docs":
            targets.extend(docs_targets(path))
        elif stat.S_ISREG(mode):
            targets.append(path)
        else:
            raise ValueError(f"{path}: not a regular file")
    if not targets:
        raise ValueError("no scannable documentation files")
    return sorted(targets)


def valid_entry(line):
    match = ENTRY.fullmatch(line)
    if not match:
        return False
    return all(part not in ("", ".", "..") for part in match[1].split("/"))


def load_allowlist(path):
    try:
        mode = checked_mode(path)
    except FileNotFoundError:
        return set()
    if not stat.S_ISREG(mode):
        raise ValueError(f"{path}: allowlist is not a regular file")
    entries = set()
    try:
        lines = path.read_text(encoding="utf-8").split("\n")
    except (OSError, UnicodeDecodeError) as exc:
        raise ValueError(f"{path}: unreadable: {exc}") from exc
    for number, line in enumerate(lines, 1):
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not valid_entry(line):
            raise ValueError(f"{path}:{number}: malformed allowlist entry")
        entries.add(line)
    return entries


def line_key(rel: str, content: str) -> str:
    digest = hashlib.sha256(content.encode("utf-8")).hexdigest()[:16]
    return f"{rel}:{digest}"


def file_findings(path, root, allow, allowlist_name):
    rel = path.relative_to(root).as_posix()
    try:
        text = path.read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError) as exc:
        yield f"{rel}: unreadable: {exc}"
        return
    for i, content in enumerate(text.splitlines(), start=1):
        if not CYRILLIC.search(content):
            continue
        key = line_key(rel, content)
        if key not in allow:
            yield (f"{rel}:{i}: cyrillic found: {content.strip()!r}\n"
                   f"  allowlist entry ({allowlist_name}): {key}")


def check_docs(root=ROOT, allowlist_path=None) -> int:
    errs = []
    try:
        checked_mode(root)
        allowlist_name = allowlist_path
        if allowlist_path is None:
            allowlist_name = ALLOWLIST.as_posix()
            allowlist_path = root / ALLOWLIST
        if allowlist_path.parent.is_symlink():
            raise ValueError(f"{allowlist_path.parent}: symlink not allowed")
        allow = load_allowlist(allowlist_path)
        for path in scan_targets(root):
            errs.extend(file_findings(path, root, allow, allowlist_name))
    except (OSError, ValueError) as exc:
        errs.append(str(exc))
    if errs:
        print(f"docs-lang: {len(errs)} finding(s)")
        for e in errs:
            print("FAIL:", e)
        return 1
    print(f"docs-lang: OK ({len(allow)} allowlist entr"
          f"{'y' if len(allow) == 1 else 'ies'})")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="Check public docs for Cyrillic text.")
    parser.add_argument("--root", type=Path, default=ROOT, help="repository root")
    return check_docs(parser.parse_args().root)


if __name__ == "__main__":
    sys.exit(main())
