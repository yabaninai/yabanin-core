"""Wiring invariants and verdicts for the dashboard-browser gate.

The dashboard unit list (`npm test`) must stay runnable without a browser
runtime, and every suite that drives Chromium must be registered where the
mandatory gate runs it. Binds package.json, the quality classification and
the Makefile recipe so a registration drift fails the self gate.

The gate is exercised with stubbed Node reports and with real Node test files.
"""
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / "scripts/quality"))
import dashboard_browser_runner
SPEC = importlib.util.spec_from_file_location("quality", ROOT / "scripts/quality/quality.py")
quality = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(quality)

DASHBOARD = ROOT / "web/dashboard"
PACKAGE = json.loads((DASHBOARD / "package.json").read_text(encoding="utf-8"))
GATE = "dashboard-browser"
SCRIPT = ROOT / "scripts/quality/dashboard-browser.sh"
SOURCE_SUFFIXES = (".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs")
BROWSER_USE = re.compile(r"playwright|chromium\.launch", re.IGNORECASE)
# Relative module specifiers: static imports/exports and dynamic import().
RELATIVE_IMPORT = re.compile(
    r"""(?:import|export)\b[^;'"]*?\bfrom\s*['"](\.[^'"]+)['"]"""
    r"""|import\s*\(\s*['"](\.[^'"]+)['"]"""
    r"""|import\s*['"](\.[^'"]+)['"]""")


def script_sources(script):
    """Source files named by an npm script."""
    return [part for part in PACKAGE["scripts"][script].split() if part.endswith(SOURCE_SUFFIXES)]


def resolve(importer, specifier):
    """The dashboard file a relative specifier names, or None when absent."""
    base = importer.parent / specifier
    for candidate in (base, *(Path(f"{base}{suffix}") for suffix in SOURCE_SUFFIXES),
                      *(base / f"index{suffix}" for suffix in SOURCE_SUFFIXES)):
        if candidate.is_file():
            return candidate.resolve()
    return None


def reachable_sources(start):
    """`start` plus every existing file its relative imports reach (a script
    entry naming no file reaches nothing; node itself ignores such a path)."""
    if not start.is_file():
        return set()
    seen, queue = set(), [start.resolve()]
    while queue:
        path = queue.pop()
        if path in seen:
            continue
        seen.add(path)
        for groups in RELATIVE_IMPORT.findall(path.read_text(encoding="utf-8")):
            target = resolve(path, next(specifier for specifier in groups if specifier))
            if target is not None:
                queue.append(target)
    return seen


def uses_browser(path):
    return bool(BROWSER_USE.search(path.read_text(encoding="utf-8")))


def result(number, title, status="ok", directive="", indent="", kind="test"):
    """One node result: the point line and the YAML block under it."""
    marker = f" # {directive}" if directive else ""
    return (f"{indent}{status} {number} - {title}{marker}\n"
            f"{indent}  ---\n{indent}  duration_ms: 1.5\n{indent}  type: '{kind}'\n{indent}  ...\n")


def tap(plan, *lines, **counts):
    """A TAP report of node's own shape over `lines`, its plan, its summary.
    The summary counts one passing test unless told otherwise."""
    summary = {"tests": 1, "suites": 0, "pass": 1, "fail": 0, "cancelled": 0, "skipped": 0, "todo": 0}
    summary.update(counts)
    counted = "".join(f"# {name} {value}\n" for name, value in summary.items())
    return f"TAP version 13\n" + "".join(lines) + f"1..{plan}\n" + counted


class UnitListTests(unittest.TestCase):
    def test_cycle_keeps_transitive_browser_dependency(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            entry = root / "pages" / "unit.ts"
            api = root / "api" / "client.ts"
            browser = root / "api" / "renderer.ts"
            entry.parent.mkdir()
            api.parent.mkdir()
            entry.write_text("import '../api/client.ts'", encoding="utf-8")
            api.write_text("import '../pages/unit.ts'; import('./renderer')", encoding="utf-8")
            browser.write_text("import 'playwright'", encoding="utf-8")
            sources = reachable_sources(entry)
            self.assertEqual(sources, {entry, api, browser})
            self.assertEqual({path for path in sources if uses_browser(path)}, {browser})

    def test_unit_list_reaches_no_browser_library(self):
        # The original defect: a listed unit file imported the Chromium
        # suite, so every `npm test` run launched a browser or failed.
        for name in script_sources("test"):
            for path in reachable_sources(DASHBOARD / name):
                self.assertFalse(uses_browser(path), f"{name} reaches {path.relative_to(ROOT)}")

    def test_every_browser_suite_runs_in_the_gate_and_only_there(self):
        suites = {path.relative_to(DASHBOARD).as_posix()
                  for path in (DASHBOARD / "src").rglob("*.test.*")
                  if path.is_file() and uses_browser(path)}
        self.assertEqual(suites, set(script_sources("test:browser")))
        self.assertFalse(suites & set(script_sources("test")))

    def test_gate_list_names_existing_files(self):
        for name in script_sources("test:browser"):
            self.assertTrue((DASHBOARD / name).is_file(), name)


class GateSelectionTests(unittest.TestCase):
    def test_dashboard_sources_and_manifest_select_gate(self):
        for path in ("web/dashboard/src/pages/RequestExchange.tsx", "web/dashboard/src/i18n/en.json",
                     "web/dashboard/package.json"):
            gates = quality.classify([path])
            self.assertIn(GATE, gates, path)
            self.assertIn("dashboard", gates, path)

    def test_build_only_dashboard_files_do_not_select_gate(self):
        for path in ("web/dashboard/package-lock.json", "web/dashboard/nginx.conf",
                     "web/dashboard/vite.config.ts", "web/site/src/index.js"):
            self.assertNotIn(GATE, quality.classify([path]), path)

    def test_gate_is_in_the_web_profile_and_the_scheduled_full_profile(self):
        # The suites are registered only in test:browser, never in `npm test`,
        # so the scheduled run of `full` is what keeps them in scheduled CI.
        self.assertIn(GATE, quality.expand(["web"]))
        self.assertIn(GATE, quality.expand(["full"]))

    def test_fixture_a_suite_loads_from_outside_src_selects_gate(self):
        # src/hooks/useScopedQuery.test.ts mounts this harness; a change to
        # it alone must run the suite that loads it.
        for path in ("web/dashboard/test-fixtures/useScopedQuery.harness.tsx",
                     "web/dashboard/src/hooks/useScopedQuery.test.ts"):
            self.assertIn(GATE, quality.classify([path]), path)

    def test_plain_command_hook_selects_gate_and_a_neighbor_script_does_not(self):
        self.assertIn(GATE, quality.classify(["web/dashboard/scripts/check-browser-sandbox.mjs"]))
        self.assertNotIn(GATE, quality.classify(["web/dashboard/scripts/check-test-registry.ts"]))

    def test_gate_runs_in_the_light_lane(self):
        self.assertNotIn(GATE, quality.HEAVY_GATES)
        self.assertNotIn(GATE, quality.DOCKER_GATES)

    def test_gate_infrastructure_selects_browser_and_existing_full_gates(self):
        for path in ("scripts/quality/tap_report.py", "scripts/quality/dashboard-browser.sh",
                     "scripts/quality/dashboard_browser_runner.py", "scripts/quality/tests/test_tap_report.py",
                     "scripts/quality/tests/test_dashboard_browser_gate.py"):
            gates = quality.classify([path])
            self.assertIn(GATE, gates, path)
            self.assertTrue(set(quality.PROFILES["full"]) <= gates.keys(), path)
        # The full profile carries the gate, so a quality-infrastructure
        # change (the conservative full fallback) runs it too.
        self.assertIn(GATE, quality.classify(["scripts/quality/commands.py"]))
        mixed = quality.classify([".github/workflows/ci.yml", "docs/api/admin.openapi.yaml",
                                  "web/dashboard/package.json", "scripts/quality/tap_report.py"])
        self.assertTrue(set(quality.PROFILES["full"]) | {GATE} <= mixed.keys())


class RealNodeRunnerTests(unittest.TestCase):
    def test_apparmor_opt_in_only_wraps_the_sandboxed_spec(self):
        command = ["node", "--test", "--experimental-strip-types", "/fixture/spec.ts"]
        path = Path(command[-1])
        spec = dashboard_browser_runner.SANDBOXED_SPEC
        with patch.dict(os.environ, {"QUALITY_CHROMIUM_APPARMOR": "0"}):
            self.assertEqual(dashboard_browser_runner.spec_command(spec, path), command)
        with patch.dict(os.environ, {"QUALITY_CHROMIUM_APPARMOR": "1"}):
            self.assertEqual(dashboard_browser_runner.spec_command(spec, path),
                             ["aa-exec", "-p", "chrome", "--", *command])
            self.assertEqual(dashboard_browser_runner.spec_command("other.test.ts", path), command)

    def test_each_registered_spec_must_run_tests_including_nested_tests(self):
        with tempfile.TemporaryDirectory(prefix="browser-specs-") as temp:
            root = Path(temp)
            dashboard = root / "web/dashboard"
            dashboard.mkdir(parents=True)
            package = {"scripts": {"test:browser": "node --test --experimental-strip-types empty.test.js full.test.js"}}
            (dashboard / "package.json").write_text(json.dumps(package))
            empty = dashboard / "empty.test.js"
            empty.write_text("")
            (dashboard / "full.test.js").write_text(
                "const {test, describe} = require('node:test');\n"
                "test('ordinary', () => {});\n"
                "test('parent', async t => { await t.test('child', () => {}); });\n"
                "describe('outer', () => describe('inner', () => test('nested', () => {})));\n")
            combined = subprocess.run(["node", "--test", "--test-reporter=tap", str(empty),
                                       str(dashboard / "full.test.js")], text=True, capture_output=True, timeout=30)
            self.assertEqual(combined.returncode, 0, combined.stderr)
            self.assertIn(f"ok 1 - {empty}", combined.stdout)
            self.assertIn("nested", combined.stdout)
            command = [sys.executable, str(ROOT / "scripts/quality/dashboard_browser_runner.py")]
            bad = subprocess.run(command, cwd=root, text=True, capture_output=True, timeout=30)
            self.assertEqual(bad.returncode, 1, bad.stdout + bad.stderr)
            self.assertIn(f"no test ran in requested spec: {empty}", bad.stderr)
            package["scripts"]["test:browser"] = "node --test --experimental-strip-types full.test.js empty.test.js"
            (dashboard / "package.json").write_text(json.dumps(package))
            bad_last = subprocess.run(command, cwd=root, text=True, capture_output=True, timeout=30)
            self.assertEqual(bad_last.returncode, 1, bad_last.stdout + bad_last.stderr)
            self.assertIn("nested", bad_last.stdout)
            self.assertIn(f"no test ran in requested spec: {empty}", bad_last.stderr)
            empty.write_text("const {test} = require('node:test'); test('real named test', () => {});\n")
            good = subprocess.run(command, cwd=root, text=True, capture_output=True, timeout=30)
            self.assertEqual(good.returncode, 0, good.stdout + good.stderr)
            self.assertIn("real named test", good.stdout)
            self.assertIn("nested", good.stdout)
            empty.unlink()
            missing = subprocess.run(command, cwd=root, text=True, capture_output=True, timeout=30)
            self.assertEqual(missing.returncode, 1)
            self.assertIn("invalid browser spec", missing.stderr)


class GateVerdictTests(unittest.TestCase):
    """The gate script over Node stubs, without launching real browser suites."""

    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="dashboard-browser-gate-")
        self.addCleanup(temp.cleanup)
        self.work = Path(temp.name)
        self.bin = self.work / "bin"
        self.bin.mkdir()
        self.report = self.work / "report.tap"
        self.ran = self.work / "ran"
        self.env = dict(os.environ, PATH=f"{self.bin}{os.pathsep}{os.environ.get('PATH', '')}",
                        GATE_REPORT=str(self.report), GATE_RAN=str(self.ran))

    def stub(self, name, body):
        path = self.bin / name
        path.write_text(f"#!/bin/sh\n{body}\n", encoding="utf-8")
        path.chmod(0o755)

    def suite(self, report, status=0):
        """The registered command answers `report` and exits `status`."""
        self.report.write_text(report, encoding="utf-8")
        self.env["GATE_STATUS"] = str(status)
        self.stub("node", 'if [ "$1" = "-e" ]; then exit 0; fi; cat "$GATE_REPORT"; : > "$GATE_RAN"; exit "$GATE_STATUS"')

    def run_gate(self):
        return subprocess.run(["bash", str(SCRIPT)], cwd=ROOT, env=self.env, text=True,
                              capture_output=True, timeout=120)

    def assert_refused(self, proc, reason):
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("FAIL dashboard-browser gate:", proc.stderr)
        self.assertIn(reason, proc.stderr)

    def test_a_captured_report_of_only_passing_tests_passes_silently(self):
        report = tap(2, result(1, "mounts the control"), result(2, "refuses a blank grant"), **{"tests": 2, "pass": 2})
        self.suite(report)

        proc = self.run_gate()

        self.assertEqual((proc.returncode, proc.stderr), (0, ""), proc.stdout)
        self.assertIn(report, proc.stdout, "the report still reaches the owner")
        self.assertTrue(self.ran.is_file())

    def test_a_real_shaped_report_passes(self):
        # npm's banner before the version line, a suite one nesting level in
        # with its own plan, and a suite line at the top level.
        report = ("\n> yabanin-dashboard@0.1.0 test:browser\n> node --test a.test.ts\n\n"
                  + tap(2, result(1, "mounts the control"), result(1, "inner", indent="    "), "    1..1\n",
                        result(2, "inspector suite", kind="suite"),
                        **{"tests": 2, "suites": 1, "pass": 2}))
        self.suite(report)

        proc = self.run_gate()

        self.assertEqual((proc.returncode, proc.stderr), (0, ""), proc.stdout)
        self.assertIn(report, proc.stdout, "the report still reaches the owner")

    def test_a_browser_that_cannot_launch_fails_before_any_suite_runs(self):
        self.suite(tap(1, result(1, "mounts the control")))
        self.stub("node", 'echo "browserType.launch: Executable does not exist" >&2; exit 1')

        proc = self.run_gate()

        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("Chromium did not launch", proc.stderr)
        self.assertIn("browserType.launch: Executable does not exist", proc.stderr)
        self.assertFalse(self.ran.exists())

    def test_a_failing_suite_exits_with_its_own_status(self):
        self.suite(tap(1, result(1, "asserts the grant is sent", status="not ok"), **{"pass": 0, "fail": 1}), status=1)

        proc = self.run_gate()

        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("not ok 1 - asserts the grant is sent", proc.stdout)

    def test_a_skipped_or_todo_suite_fails_however_its_status_reads(self):
        for marker in ("SKIP", "TODO later"):
            with self.subTest(marker=marker):
                self.suite(tap(1, result(1, "mounts the control", directive=marker), **{"pass": 0}))

                self.assert_refused(self.run_gate(), "a suite skipped itself or is marked todo")

    def test_a_passing_status_never_rescues_a_failing_run(self):
        self.suite(tap(1, result(1, "mounts the control")), status=1)

        self.assertEqual(self.run_gate().returncode, 1)

    def test_a_zero_status_is_no_evidence_on_its_own(self):
        # The command exits 0 over each report; only the report can say
        # whether a run happened, and each of these does not evidence one.
        passing = tap(1, result(1, "mounts the control"))
        nested = result(1, "inner", indent="    ", status="not ok") + result(1, "suite", kind="suite")
        reports = (
            ("a failed test", tap(1, result(1, "asserts the grant is sent", status="not ok"),
                                  **{"pass": 0, "fail": 1}), "a test failed"),
            ("a failed subtest under a passing suite line", tap(1, nested, **{"tests": 1, "suites": 1}), "a test failed"),
            ("a bail out", tap(1, result(1, "mounts the control"), "Bail out! chromium crashed\n"), "bailed out"),
            ("a plan over more results than ran", tap(3, result(1, "mounts the control"), result(2, "refuses a blank grant"),
                                                      **{"tests": 3, "pass": 3}), "does not count its 2 passing results"),
            ("a summary without a result", tap(1), "does not count its 0 passing results"),
            ("a truncated summary", "TAP version 13\n" + result(1, "mounts the control") + "1..1\n# tests 1\n",
             "no test ran: the TAP summary has no '# suites' line"),
            ("a failure the status hid", tap(1, result(1, "mounts the control"), **{"pass": 0, "fail": 1}),
             "counts fail 1"),
            ("a cancellation", tap(1, result(1, "mounts the control"), **{"pass": 0, "cancelled": 1}),
             "counts cancelled 1"),
            ("a line that is not TAP", tap(1, result(1, "mounts the control"), "stray console output\n"),
             "not a TAP line: 'stray console output'"),
            ("zero tests", tap(0, **{"tests": 0, "pass": 0}), "no test ran"),
            ("mangled count", passing.replace("# tests 1", "# tests one"), "no test ran"),
            ("no summary", "TAP version 13\n" + result(1, "mounts the control") + "1..1\n", "no test ran"),
            ("not TAP", "✔ mounts the control (12ms)\nℹ tests 1\nℹ pass 1\n", "not a TAP report"),
            ("banner only", "\n> yabanin-dashboard@0.1.0 test:browser\n> node --test a.test.ts\n",
             "no TAP version 13 line"),
            ("empty", "", "no TAP version 13 line"),
        )
        for name, report, reason in reports:
            with self.subTest(report=name):
                self.suite(report)

                self.assert_refused(self.run_gate(), reason)

        # Positive controls for the two guards a malformed report could hide
        # behind: the same results pass with the plan and the summary whole.
        for name, report in (("plain", passing), ("a nested suite", tap(
                1, result(1, "inner", indent="    "), "    1..1\n", result(1, "suite", kind="suite"),
                **{"suites": 1}))):
            with self.subTest(report=name):
                self.suite(report)

                proc = self.run_gate()

                self.assertEqual((proc.returncode, proc.stderr), (0, ""), proc.stdout)

    def test_a_missing_verdict_script_fails_the_gate(self):
        # python3 absent from PATH: nothing can vouch for the report.
        self.suite(tap(1, result(1, "mounts the control")))
        self.stub("python3", "exit 127")

        self.assert_refused(self.run_gate(), "browser spec runner failed (exit 127)")


class RecipeTests(unittest.TestCase):
    def setUp(self):
        self.makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
        self.script = (ROOT / "scripts/quality/dashboard-browser.sh").read_text(encoding="utf-8")

    def test_make_recipe_runs_the_gate_script(self):
        self.assertIn("_quality-dashboard-browser:", self.makefile)
        block = self.makefile.split("_quality-dashboard-browser:")[1].split("\n\n")[0]
        self.assertIn("scripts/quality/dashboard-browser.sh", block)
        self.assertIn("_quality-dashboard-browser", self.makefile.split(".PHONY: _quality-self")[1].split("\n")[0])

    def test_gate_script_runs_the_registered_command_and_never_skips(self):
        self.assertIn("scripts/quality/dashboard_browser_runner.py", self.script)
        self.assertNotIn("exit 77", self.script)
        # The verdict is a script of its own: the gate must read it from the
        # capture and refuse whatever it names.
        self.assertTrue((ROOT / "scripts/quality/tap_report.py").is_file())

    def test_gate_guards_read_the_reporter_it_pins(self):
        # The skip/todo guards read TAP markers: the spec reporter spells a
        # skip differently and the dot reporter prints no markers at all.
        # The pin replaces an inherited NODE_OPTIONS: node refuses two
        # --test-reporter values, so appending one could break the run.
        runner = (ROOT / "scripts/quality/dashboard_browser_runner.py").read_text(encoding="utf-8")
        self.assertIn('NODE_OPTIONS="--test-reporter=tap"', runner)
        # A passing todo reads as `ok` in TAP: the verdict must refuse it.
        with (ROOT / "scripts/quality/tap_report.py").open(encoding="utf-8") as source:
            self.assertIn("(SKIP|TODO)", source.read())
        # A launcher failure reaches the owner: stderr is neither discarded
        # nor folded into the report the guards grep.
        self.assertNotIn("2>&1", self.script)

    def test_pull_request_gate_provisions_the_browser(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
        self.assertIn("npx --prefix web/dashboard playwright install chromium", workflow)

    def test_readme_gate_commands_name_real_make_targets(self):
        # The README once sent the reader to `make quality-dashboard-browser`,
        # a target that never existed (leaves run through quality.py run).
        readme = (ROOT / "scripts/quality/README.md").read_text(encoding="utf-8")
        targets = {word for line in self.makefile.splitlines()
                   if ":" in line and not line.startswith("\t")
                   for word in line.split(":")[0].split()}
        for target in sorted(set(re.findall(r"make ([a-z][a-z0-9-]*)", readme))):
            self.assertTrue(target in targets, f"the README names `make {target}`, which is no Makefile target")


if __name__ == "__main__":
    unittest.main()
