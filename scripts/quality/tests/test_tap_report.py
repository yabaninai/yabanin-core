"""Verdicts of scripts/quality/tap_report.py over hand-written TAP reports.

Every report below is node 22's TAP shape, written out by hand: a result
line, its YAML block, then the plan and the summary. The expected reason of
each refusal is the whole message, so a refusal for the wrong reason fails.
"""
import errno
import importlib.util
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
SCRIPT = ROOT / "scripts/quality/tap_report.py"
SPEC = importlib.util.spec_from_file_location("tap_report", SCRIPT)
tap_report = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(tap_report)

NO_VERSION = "the report carries no TAP version 13 line"
NO_CLEAN_PASS = "the run was not a clean pass"


def result(number, title="a test", indent="", status="ok", directive="", kind="test"):
    """One node result: the point line and the YAML block node prints under it."""
    marker = f" # {directive}" if directive else ""
    return (f"{indent}{status} {number} - {title}{marker}\n"
            f"{indent}  ---\n{indent}  duration_ms: 1.5\n{indent}  type: '{kind}'\n{indent}  ...\n")


def summary(**counts):
    """node's summary; a full passing run of one test unless told otherwise."""
    lines = {"tests": 1, "suites": 0, "pass": 1, "fail": 0, "cancelled": 0, "skipped": 0, "todo": 0}
    lines.update(counts)
    return "".join(f"# {name} {value}\n" for name, value in lines.items()) + "# duration_ms 1.5\n"


def report(*parts):
    return "TAP version 13\n" + "".join(parts)


PASSING = report(result(1), "1..1\n", summary())
INNER = result(1, "inner", indent="    ") + result(2, "inner failing", indent="    ", status="not ok")
SUITE = INNER + "    1..2\n" + result(1, "suite", kind="suite")
SKIP_OR_TODO = "a suite skipped itself or is marked todo; a mandatory browser suite must run or fail"

REFUSED = (
    ("an empty report", "", NO_VERSION),
    ("only npm's banner", "\n> yabanin-dashboard@0.1.0 test:browser\n> node --test a.test.ts\n", NO_VERSION),
    ("another reporter's shape", "✔ mounts the control (12ms)\nℹ tests 1\n",
     "not a TAP report: '✔ mounts the control (12ms)' precedes TAP version 13"),
    ("zero tests", report("1..0\n", summary(tests=0, **{'pass': 0})), "no test ran: the TAP plan 1..0 declares no test"),
    ("no plan", report(result(1), summary()), "the report carries no top-level plan"),
    ("no summary", report(result(1), "1..1\n"), "no test ran: the TAP summary has no '# tests' line"),
    ("truncated summary", report(result(1), "1..1\n# tests 1\n# suites 0\n# pass 1\n"),
     "no test ran: the TAP summary has no '# fail' line"),
    ("plan over fewer results", report(result(1), result(2), "1..3\n", summary(tests=3, **{'pass': 3})),
     "the TAP plan 1..3 does not count its 2 passing results"),
    ("plan over more results", report(result(1), result(2), "1..1\n", summary()),
     "the TAP plan 1..1 does not count its 2 passing results"),
    ("summary without a result", report("1..1\n", summary()), "the TAP plan 1..1 does not count its 0 passing results"),
    ("a failed test", report(result(1, status="not ok"), "1..1\n", summary(**{'pass': 0}, fail=1)),
     "a test failed: 'not ok 1 - a test'"),
    ("a failed subtest under a passing suite line", report(SUITE, "1..1\n", summary(tests=2, suites=1, **{'pass': 2})),
     "a test failed: 'not ok 2 - inner failing'"),
    ("a bail out", report(result(1), "Bail out! chromium crashed\n", "1..1\n", summary()),
     "the run bailed out: 'Bail out! chromium crashed'"),
    ("a skipped test", report(result(1, directive="SKIP no browser"), "1..1\n", summary(**{'pass': 0}, skipped=1)),
     f"{SKIP_OR_TODO}: 'ok 1 - a test # SKIP no browser'"),
    ("a passing todo", report(result(1, directive="TODO later"), "1..1\n", summary(**{'pass': 0}, todo=1)),
     f"{SKIP_OR_TODO}: 'ok 1 - a test # TODO later'"),
    ("a failing todo", report(result(1, status="not ok", directive="TODO later"), "1..1\n", summary(**{'pass': 0}, todo=1)),
     f"{SKIP_OR_TODO}: 'not ok 1 - a test # TODO later'"),
    ("a name carrying the marker", report(result(1, "keeps the # SKIP marker out"), "1..1\n", summary()),
     f"{SKIP_OR_TODO}: 'ok 1 - keeps the # SKIP marker out'"),
    ("a nested skipped test", report(result(1, "inner", indent="    ", directive="SKIP reason"),
                                     "    1..1\n", result(1, "suite", kind="suite"), "1..1\n",
                                     summary(tests=1, suites=1, **{'pass': 0}, skipped=1)),
     f"{SKIP_OR_TODO}: 'ok 1 - inner # SKIP reason'"),
    ("a failure the status hid", report(result(1), "1..1\n", summary(**{'pass': 0}, fail=1)),
     f"the TAP summary counts fail 1: {NO_CLEAN_PASS}"),
    ("a cancellation", report(result(1), "1..1\n", summary(**{'pass': 0}, cancelled=1)),
     f"the TAP summary counts cancelled 1: {NO_CLEAN_PASS}"),
    ("a skipped count", report(result(1), "1..1\n", summary(**{'pass': 0}, skipped=1)),
     f"the TAP summary counts skipped 1: {NO_CLEAN_PASS}"),
    ("a todo count", report(result(1), "1..1\n", summary(**{'pass': 0}, todo=1)),
     f"the TAP summary counts todo 1: {NO_CLEAN_PASS}"),
    ("a summary larger than the results", report(result(1), "1..1\n", summary(tests=2, **{'pass': 2})),
      "the TAP summary counts tests 2; the report holds 1"),
    ("a summary smaller than the results", report(result(1), result(2), "1..2\n", summary()),
      "the TAP summary counts tests 1; the report holds 2"),
    ("a mangled count", report(result(1), "1..1\n", summary().replace("# tests 1", "# tests one")),
     "no test ran: the TAP summary line '# tests one' is not a count"),
    ("a count without a value", report(result(1), "1..1\n", summary().replace("# tests 1", "# tests")),
     "no test ran: the TAP summary line '# tests' is not a count"),
    ("a duplicated count", report(result(1), "1..1\n", summary() + "# tests 1\n"),
     "the TAP summary counts 'tests' twice"),
    ("a result after the plan", report(result(1), "1..1\n", result(2), summary(tests=2, **{'pass': 2})),
     "a result follows the top-level plan: 'ok 2 - a test'"),
    ("a second top-level plan", report(result(1), "1..1\n", "1..1\n", summary()),
     "a plan follows the top-level plan: '1..1'"),
    ("a plan before its results", report("1..1\n", result(1), summary()),
     "the TAP plan 1..1 does not count its 0 passing results"),
    ("a nested plan over fewer results", report(result(1, "inner", indent="    "), "    1..2\n",
                                                result(1, "suite", kind="suite"), "1..1\n",
                                                summary(tests=2, suites=1, **{'pass': 2})),
     "the TAP plan 1..2 does not count its 1 passing results"),
    ("an unbalanced nested plan", report(result(1, "inner", indent="    "), "    1..1\n",
                                           result(1, "plain parent", kind="unknown"), "1..1\n",
                                           summary(tests=2, **{'pass': 2})),
     "a TAP diagnostic must have exactly one unambiguous result type"),
    ("a nested plan cannot drift between sibling parents", report(
        result(1, "child", indent="    "), "    1..1\n", result(1, "first parent"),
        result(2, "second parent", kind="suite"), "1..2\n",
        summary(tests=2, suites=1, **{'pass': 3})),
     "a suite result has no nested plan"),
    ("two sibling plans before their parent results", report(
        result(1, "a", indent="    "), "    1..1\n", result(1, "b", indent="    "),
        "    1..1\n", result(1, "first", kind="suite"), result(2, "second", kind="suite"),
        "1..2\n", summary(tests=2, suites=2, **{'pass': 2})),
     "a nested TAP plan must be followed by its parent result"),
    ("a zero-test nested file", report("    1..0\n", result(1, "empty file", kind="suite"),
                                       "1..1\n", summary(tests=0, suites=1, **{'pass': 0})),
     "no test ran: the nested TAP plan 1..0 declares no test"),
    ("a zero-test file beside a passing file", report(
        result(1, "test", indent="    "), "    1..1\n", result(1, "passing file", kind="suite"),
        result(2, "empty file", kind="suite"),
        "1..2\n", summary(tests=1, suites=2, **{'pass': 1})),
     "a suite result has no nested plan"),
    ("suite results without their plan", report(result(1, "inner", indent="    "),
                                                result(1, "suite", kind="suite"), "1..1\n",
                                                summary(tests=2, suites=1, **{'pass': 2})),
     "results of a suite have no plan: the report is truncated"),
    ("a line that is not TAP", report(result(1), "stray console output\n", "1..1\n", summary()),
     "not a TAP line: 'stray console output'"),
    ("a second version line", report("TAP version 13\n", result(1), "1..1\n", summary()),
     "not a TAP line: 'TAP version 13'"),
    ("an unattached YAML block", report("  ---\n  forged: true\n  ...\n", result(1), "1..1\n", summary()),
     "a YAML block is not attached to its TAP result"),
    ("a stray block end", report(result(1), "...\n", "1..1\n", summary()), "not a TAP line: '...'"),
    ("a report cut inside a YAML block", "TAP version 13\nok 1 - a test\n  ---\n  duration_ms: 1.5\n",
     "the report ends inside a result's YAML block"),
    ("an indentation that is no nesting level", report(result(1, indent="  "), "1..1\n", summary()),
     "2 spaces of indentation is not a TAP nesting level (a multiple of 4)"),
)

ACCEPTED = (
    ("two plain results", report(result(1), result(2), "1..2\n", summary(tests=2, **{'pass': 2}))),
    ("npm's banner and blank lines before the version line",
     "\n> yabanin-dashboard@0.1.0 test:browser\n> node --test a.test.ts\n\n" + PASSING + "\n"),
    ("a suite nested in a suite, beside a plain test", report(
        result(1, "a", indent="    "),
        result(1, "b", indent="        "), "        1..1\n", result(2, "inner", indent="    ", kind="suite"),
        "    1..2\n", result(1, "outer", kind="suite"),
        "# Subtest: top\n", result(2, "top"), "1..2\n", summary(suites=2, tests=3, **{'pass': 3}))),
    ("a test containing a subtest", report(
        result(1, "child", indent="    "), "    1..1\n", result(1, "parent"),
        "1..1\n", summary(tests=2, **{'pass': 2}))),
    ("comments and a quoted YAML block", report(
        "# Subtest: quotes TAP text\n", result(1, "quotes TAP text").replace("  ...\n", "  error: |-\n    ok 9 - forged\n"
        "    # tests 99\n    Bail out! forged\n    1..99\n  ...\n"),
        "# a diagnostic line\n", "1..1\n", "# duration_ms 9.25\n" + summary())),
)


class VerdictTests(unittest.TestCase):
    def test_diagnostics_belong_to_exactly_one_point(self):
        block = "  ---\n  type: 'suite'\n  ...\n"
        forged = report(result(1) + block, "ok 2 - missing\n", "1..2\n",
                        summary(tests=1, suites=1))
        self.assertIsNotNone(tap_report.verdict(forged))
        for types in ("type: 'test'\n  type: 'suite'", "type: 'test'\n  type: 'test'",
                      "type: 'test'\n  'type': 'suite'",
                      "type: unknown", "other: test"):
            text = PASSING.replace("type: 'test'", types)
            self.assertEqual(tap_report.verdict(text),
                             "a TAP diagnostic must have exactly one unambiguous result type")
        self.assertEqual(tap_report.verdict(report("ok 1 - missing\n1..1\n", summary())),
                         "a TAP result has no diagnostic block")

    def test_unplanned_children_cannot_be_borrowed_by_a_sibling(self):
        text = report(result(1, "orphan", indent="    "), result(1, "first"),
                      result(1, "child", indent="    "), "    1..2\n",
                      result(2, "second", kind="suite"), "1..2\n",
                      summary(tests=3, suites=1, **{'pass': 3}))
        self.assertEqual(tap_report.verdict(text),
                         "results of a suite have no plan: the report is truncated")

    def test_a_complete_passing_report_evidences_the_run(self):
        for name, text in ACCEPTED:
            with self.subTest(report=name):
                self.assertIsNone(tap_report.verdict(text), text)

    def test_anything_else_is_refused_by_name(self):
        for name, text, reason in REFUSED:
            with self.subTest(report=name):
                self.assertEqual(tap_report.verdict(text), reason, text)

    def test_node_22_emits_a_benign_nested_t_test_report(self):
        source = ("const test = require('node:test');\n"
                  "test('parent', async t => {\n"
                  "  await t.test('child', () => {});\n"
                  "});\n"
                  "test('sibling', () => {});\n")
        with tempfile.TemporaryDirectory(prefix="node-tap-") as work:
            spec = Path(work) / "benign.test.cjs"
            spec.write_text(source, encoding="utf-8")
            proc = subprocess.run(
                ["node", "--test", "--test-reporter=tap", str(spec)],
                text=True, capture_output=True, timeout=30,
            )
        self.assertTrue(proc.stdout.startswith("TAP version 13\n"), proc.stdout)
        self.assertIsNone(tap_report.verdict(proc.stdout), proc.stdout)
        changed_suites = proc.stdout.replace("# suites 0", "# suites 1")
        self.assertIn("the TAP summary counts suites 1; the report holds 0",
                      tap_report.verdict(changed_suites))

    def test_node_22_sibling_subtest_and_suite_and_empty_suite_policy(self):
        source = ("const { test, describe, it } = require('node:test');\n"
                  "test('parent', async t => { await t.test('child', () => {}); });\n"
                  "describe('suite', () => { it('member', () => {}); });\n")
        with tempfile.TemporaryDirectory(prefix="node-tap-") as work:
            spec = Path(work) / "siblings.test.cjs"
            spec.write_text(source, encoding="utf-8")
            proc = subprocess.run(["node", "--test", "--test-reporter=tap", str(spec)],
                                  text=True, capture_output=True, timeout=30)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIsNone(tap_report.verdict(proc.stdout), proc.stdout)
            suite_block = re.search(r"(?m)^  ---\n(?:  .*\n)*?  type: 'suite'\n(?:  .*\n)*?  \.\.\.\n", proc.stdout)
            self.assertIsNotNone(suite_block, proc.stdout)
            forged = proc.stdout[:suite_block.start()] + proc.stdout[suite_block.end():]
            first_end = re.search(r"(?m)^  \.\.\.\n", forged).end()
            forged = forged[:first_end] + suite_block.group() + forged[first_end:]
            self.assertEqual(tap_report.verdict(forged), "a YAML block is not attached to its TAP result")
            spec.write_text(source + "describe('empty', () => {});\n", encoding="utf-8")
            empty = subprocess.run(["node", "--test", "--test-reporter=tap", str(spec)],
                                   text=True, capture_output=True, timeout=30)
        self.assertEqual(empty.returncode, 0, empty.stderr)
        self.assertEqual(tap_report.verdict(empty.stdout), "a suite result has no nested plan")


class CommandLineTests(unittest.TestCase):
    def run_verdict(self, *paths):
        return subprocess.run([sys.executable, str(SCRIPT), *paths], text=True, capture_output=True, timeout=60)

    def run_verdict_unprivileged(self, locked):
        if sys.platform != "linux":
            self.skipTest("dropping root credentials for the locked report requires Linux")
        # The dropped user may not be able to traverse the checkout or TMPDIR ancestors.
        work = locked.parent
        script = work / SCRIPT.name
        shutil.copyfile(SCRIPT, script)
        script.chmod(0o644)
        work.chmod(0o711)
        proc = subprocess.run(
            [sys.executable, script.name, locked.name], cwd=work,
            extra_groups=(), group=65534, user=65534,
            text=True, capture_output=True, timeout=60,
        )
        self.assertEqual(proc.stderr, "", proc)
        self.assertIn(f"[Errno {errno.EACCES}]", proc.stdout, proc)
        self.assertTrue(proc.stdout.rstrip().endswith(repr(locked.name)), proc)
        return proc

    def test_the_command_line_exits_zero_and_silent_only_for_a_passing_report(self):
        with tempfile.TemporaryDirectory(prefix="tap-report-") as work:
            passing, refused = Path(work) / "passing.tap", Path(work) / "refused.tap"
            passing.write_text(PASSING, encoding="utf-8")
            refused.write_text(report(result(1, status="not ok"), "1..1\n"), encoding="utf-8")

            done = self.run_verdict(str(passing))
            failed = self.run_verdict(str(refused))

        self.assertEqual((done.returncode, done.stdout, done.stderr), (0, "", ""))
        self.assertEqual(failed.returncode, 1)
        self.assertEqual(failed.stdout.strip(), "a test failed: 'not ok 1 - a test'")

    def test_a_report_that_cannot_be_read_is_refused_by_name(self):
        # Python resolves the script to an absolute path even with a relative argument.
        temp = tempfile.TemporaryDirectory(prefix="tap-report-", dir="/tmp" if sys.platform == "linux" and os.geteuid() == 0 else None)
        self.addCleanup(temp.cleanup)
        locked = Path(temp.name) / "locked.tap"
        locked.write_text(PASSING, encoding="utf-8")
        self.addCleanup(locked.chmod, 0o600)
        locked.chmod(0)
        for name, path in (("absent", Path(temp.name) / "absent.tap"), ("locked", locked),
                           ("a directory", Path(temp.name))):
            with self.subTest(report=name):
                if name == "locked" and hasattr(os, "geteuid") and os.geteuid() == 0:
                    proc = self.run_verdict_unprivileged(path)
                else:
                    proc = self.run_verdict(str(path))
                self.assertEqual(proc.returncode, 1)
                self.assertIn("the captured TAP report could not be read:", proc.stdout)
        self.assertEqual(self.run_verdict().returncode, 2)


if __name__ == "__main__":
    unittest.main()
