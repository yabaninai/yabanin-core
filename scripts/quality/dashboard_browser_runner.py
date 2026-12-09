"""Run each registered dashboard browser spec separately and verify its TAP."""
import json
import os
from pathlib import Path
import shlex
import subprocess
import sys

from tap_report import verdict


def registered_command(dashboard):
    package = json.loads((dashboard / "package.json").read_text(encoding="utf-8"))
    tokens = shlex.split(package["scripts"]["test:browser"])
    if tokens[:3] != ["node", "--test", "--experimental-strip-types"]:
        raise ValueError("test:browser must explicitly invoke node --test --experimental-strip-types")
    specs = tokens[3:]
    if not specs or len(specs) != len(set(specs)):
        raise ValueError("test:browser must name distinct spec files")
    for spec in specs:
        path = dashboard / spec
        if spec.startswith("-") or not path.is_file() or not spec.endswith((".test.ts", ".test.js", ".test.mjs", ".test.cjs")):
            raise ValueError(f"invalid browser spec: {spec}")
    return specs


def run(dashboard):
    specs = registered_command(dashboard)
    for spec in specs:
        path = (dashboard / spec).resolve()
        env = dict(os.environ, NODE_OPTIONS="--test-reporter=tap")
        proc = subprocess.run(["node", "--test", "--experimental-strip-types", str(path)],
                              cwd=dashboard, env=env, stdout=subprocess.PIPE)
        sys.stdout.buffer.write(proc.stdout)
        sys.stdout.buffer.flush()
        if proc.returncode:
            return proc.returncode
        reason = verdict(proc.stdout.decode("utf-8", errors="replace"), path)
        if reason:
            raise ValueError(reason)
    return 0


def main():
    try:
        return run(Path("web/dashboard").resolve())
    except (OSError, ValueError, KeyError, TypeError) as error:
        print(f"FAIL dashboard-browser gate: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
