"""Selection, partition and fail-closed controls for the self-selector gate."""
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / "scripts/quality"))
SPEC = importlib.util.spec_from_file_location("quality", ROOT / "scripts/quality/quality.py")
quality = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(quality)
TESTS_DIR = ROOT / quality.SELF_TESTS_DIR
sys.path.insert(0, str(TESTS_DIR))

# Selector dependencies that must always select self-selector, even when an
# earlier Markdown or Go branch also matches them.
INFRASTRUCTURE_PATHS = (
    "Makefile", ".golangci.yml", "go.mod", "go.sum",
    "scripts/quality/quality.py",
    "scripts/quality/README.md",
    "scripts/quality/go_policy/critical_scope.py",
    "scripts/quality/go_policy/critical_conservative.py",
    "scripts/quality/go_policy/critical.py",
    "scripts/quality/go_policy/critical.json",
    "scripts/quality/go_policy/source.py",
    "scripts/quality/go_policy/units.go",
    "scripts/quality/tests/test_critical_scope.py",
    ".github/workflows/ci.yml",
    ".github/workflows/NOTE.md",
    ".opencode/skills/go-static-analysis/SKILL.md",
)
# Paths outside selector dependencies that should keep self but not self-selector.
UNRELATED_PATHS = (
    "README.md", "docs/guide.md", "pkg/auth/auth.go",
    "web/dashboard/src/App.tsx", "web/site/src/index.ts", "e2e/flow.spec.ts",
    "design/tokens.css", "sdks/node/src/index.js", "sdks/python/src/yabanin.py",
    "services/subscription-bridge/src/index.ts", "datasets/eval/golden_routing.jsonl",
)


def collected_ids(suite):
    ids = set()
    for item in suite:
        if isinstance(item, unittest.TestSuite):
            ids |= collected_ids(item)
        else:
            ids.add(item.id())
    return ids


def loaded_suite(gate):
    return unittest.TestLoader().loadTestsFromNames(
        quality.self_test_modules(TESTS_DIR, gate))


class GateSelectionTests(unittest.TestCase):
    def test_full_profile_runs_the_selector_once_right_after_self(self):
        gates = quality.expand(["full"])
        self.assertEqual(gates.count("self-selector"), 1)
        self.assertEqual(gates[gates.index("self") + 1], "self-selector")

    def test_selector_is_selectable_alone_and_outside_the_self_profile(self):
        self.assertEqual(quality.expand(["self-selector"]), ["self-selector"])
        self.assertNotIn("self-selector", quality.expand(["self"]))
        entry = quality.gate_entry("self-selector", Path("/evidence"))
        self.assertEqual(entry["command"],
                         ["make", "--no-print-directory", "_quality-self-selector"])
        self.assertEqual(entry["log"], "self-selector.log")

    def test_selector_shares_the_serialized_go_lane_with_self(self):
        self.assertIn("self-selector", quality.HEAVY_GATES)
        self.assertNotIn("self-selector", quality.LIGHT_GATES)
        self.assertNotIn("self-selector", quality.DOCKER_GATES)

    def test_infrastructure_changes_select_self_and_selector(self):
        for path in INFRASTRUCTURE_PATHS:
            with self.subTest(path=path):
                gates = quality.classify([path])
                self.assertIn("self", gates)
                self.assertIn("self-selector", gates)

    def _git_repo(self, root):
        env = {"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@e.invalid",
               "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@e.invalid"}
        run = lambda *args: subprocess.run(
            ["git", "-C", str(root), *args], check=True, capture_output=True, text=True, env=env)
        run("init", "-q")
        return run

    def test_git_rename_of_selector_helper_selects_gate(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            run_git = self._git_repo(repo)
            helper = repo / "scripts/quality/go_policy/units.go"
            helper.parent.mkdir(parents=True)
            helper.write_text("package main\n")
            run_git("add", ".")
            run_git("commit", "-q", "-m", "base")
            base = run_git("rev-parse", "HEAD").stdout.strip()
            run_git("mv", "scripts/quality/go_policy/units.go", "scripts/quality/go_policy/units.md")
            paths, _ = quality.changed_paths(repo, base)
            self.assertEqual(paths, ["scripts/quality/go_policy/units.go", "scripts/quality/go_policy/units.md"])
            self.assertIn("self-selector", quality.classify(paths))

    def test_git_delete_only_of_selector_module_selects_gate(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            run_git = self._git_repo(repo)
            test_mod = repo / "scripts/quality/tests/test_critical_scope.py"
            test_mod.parent.mkdir(parents=True)
            test_mod.write_text("# selector\n")
            run_git("add", ".")
            run_git("commit", "-q", "-m", "base")
            base = run_git("rev-parse", "HEAD").stdout.strip()
            run_git("rm", "-q", "scripts/quality/tests/test_critical_scope.py")
            paths, _ = quality.changed_paths(repo, base)
            self.assertEqual(paths, ["scripts/quality/tests/test_critical_scope.py"])
            self.assertIn("self-selector", quality.classify(paths))

    def test_unclassified_fallback_keeps_conservative_full_selection(self):
        gates = quality.classify(["scripts/quickstart/init-env.sh"])
        self.assertIn("self-selector", gates)
        self.assertFalse(quality._selects_selector_suite("scripts/quickstart/init-env.sh"))

    def test_unrelated_changes_keep_self_but_not_the_selector(self):
        for path in UNRELATED_PATHS:
            with self.subTest(path=path):
                gates = quality.classify([path])
                self.assertIn("self", gates)
                self.assertNotIn("self-selector", gates)


class MembershipEquivalenceTests(unittest.TestCase):
    def test_partitions_reproduce_the_previous_discovery_without_overlap(self):
        # Oracle: the pre-split `unittest discover -s scripts/quality/tests`
        # command's own discovery of test ids.
        previous = collected_ids(unittest.TestLoader().discover(
            str(TESTS_DIR), pattern="test_*.py"))
        self_ids = collected_ids(loaded_suite("self"))
        selector_ids = collected_ids(loaded_suite("self-selector"))
        self.assertTrue(selector_ids)
        self.assertTrue(self_ids.isdisjoint(selector_ids))
        self.assertEqual(self_ids | selector_ids, previous)
        self.assertEqual({name.split(".")[0] for name in selector_ids},
                         {"test_critical_scope"})

    def test_partitions_cover_every_test_file_exactly_once(self):
        self_modules = quality.self_test_modules(TESTS_DIR, "self")
        selector_modules = quality.self_test_modules(TESTS_DIR, "self-selector")
        files = sorted(path.stem for path in TESTS_DIR.glob("test_*.py"))
        self.assertEqual(selector_modules, ["test_critical_scope"])
        self.assertEqual(len(self_modules), len(set(self_modules)))
        self.assertEqual(sorted(self_modules + selector_modules), files)


class FailClosedTests(unittest.TestCase):
    def test_renamed_or_deleted_selector_module_fails_both_gates(self):
        with tempfile.TemporaryDirectory() as tmp:
            tests_dir = Path(tmp)
            selector = tests_dir / "test_critical_scope.py"
            selector.write_text("")
            (tests_dir / "test_other.py").write_text("")
            renamed = tests_dir / "test_critical_selector.py"
            selector.rename(renamed)
            for gate in quality.SELF_GATES:
                with self.subTest(gate=gate, change="renamed"):
                    with self.assertRaises(ValueError) as caught:
                        quality.self_test_modules(tests_dir, gate)
                    self.assertIn("test_critical_scope", str(caught.exception))
            renamed.unlink()
            for gate in quality.SELF_GATES:
                with self.subTest(gate=gate, change="deleted"):
                    with self.assertRaises(ValueError):
                        quality.self_test_modules(tests_dir, gate)
            selector.write_text("")
            self.assertEqual(quality.self_test_modules(tests_dir, "self"),
                             ["test_other"])
            self.assertEqual(quality.self_test_modules(tests_dir, "self-selector"),
                             ["test_critical_scope"])

    def test_empty_partition_and_unknown_gate_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            tests_dir = Path(tmp)
            (tests_dir / "test_critical_scope.py").write_text("")
            with self.assertRaises(ValueError):
                quality.self_test_modules(tests_dir, "self")
            with self.assertRaises(ValueError):
                quality.self_test_modules(tests_dir, "static")

    def test_rerun_carries_a_passed_selector_instead_of_repeating_it(self):
        prior = {"schema_version": 2, "status": "failed", "source": {"commit": "fixture"},
                 "base": "HEAD",
                 "gates": [{"name": "self", "status": "passed", "exit_code": 0},
                           {"name": "self-selector", "status": "passed", "exit_code": 0},
                           {"name": "static", "status": "failed", "exit_code": 2}]}
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            manifest = root / "manifest.json"
            manifest.write_text(json.dumps(prior))
            captured = {}

            def capture(_root, report, *_args, **_kwargs):
                captured["gates"] = {gate["name"]: gate for gate in report["gates"]}
                captured["rerun"] = report["rerun_gates"]
                return 0

            with (mock.patch.object(quality, "snapshot", return_value=prior["source"]),
                  mock.patch.object(quality, "execute_report", side_effect=capture)):
                quality.rerun(root, manifest, 60)
            self.assertEqual(captured["gates"]["self-selector"]["log_source"], "prior")
            self.assertNotIn("self-selector", captured["rerun"])
            self.assertEqual(captured["rerun"], ["self", "static"])


class RunnerTests(unittest.TestCase):
    def test_each_gate_executes_only_its_partition_with_real_exit_codes(self):
        # A fresh interpreter per gate: the real test_critical_scope must not
        # be reused from this process's sys.modules for the fixture module.
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tests_dir = root / quality.SELF_TESTS_DIR
            tests_dir.mkdir(parents=True)

            def fixture(marker, body):
                return ("import pathlib, unittest\n\n\n"
                        "class T(unittest.TestCase):\n"
                        "    def test(self):\n"
                        f"        pathlib.Path({str(root / marker)!r}).write_text('ran')\n"
                        f"        {body}\n")

            (tests_dir / "test_critical_scope.py").write_text(fixture("selector.ran", "pass"))
            (tests_dir / "test_other.py").write_text(
                fixture("other.ran", "self.fail('known-red control')"))
            script = ("import importlib.util, pathlib, sys\n"
                      f"sys.path.insert(0, {str(ROOT / 'scripts/quality')!r})\n"
                      "spec = importlib.util.spec_from_file_location('quality', %r)\n"
                      "quality = importlib.util.module_from_spec(spec)\n"
                      "spec.loader.exec_module(quality)\n"
                      "sys.exit(quality.run_self_tests(pathlib.Path(%r), sys.argv[1]))\n"
                      % (str(ROOT / "scripts/quality/quality.py"), str(root)))

            def gate(name):
                return subprocess.run([sys.executable, "-c", script, name],
                                      capture_output=True, text=True, timeout=120)

            selector_ran, other_ran = root / "selector.ran", root / "other.ran"
            passed = gate("self-selector")
            self.assertEqual(passed.returncode, 0, passed.stderr)
            self.assertTrue(selector_ran.exists())
            self.assertFalse(other_ran.exists())
            selector_ran.unlink()
            failed = gate("self")
            self.assertEqual(failed.returncode, 1, failed.stderr)
            self.assertIn("known-red control", failed.stderr)
            self.assertFalse(selector_ran.exists())
            self.assertTrue(other_ran.exists())

    def test_skipped_selector_test_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tests_dir = root / quality.SELF_TESTS_DIR
            tests_dir.mkdir(parents=True)
            (tests_dir / "test_critical_scope.py").write_text(
                "import unittest\n\n\n"
                "class T(unittest.TestCase):\n"
                "    @unittest.skip('missing tool')\n"
                "    def test_skipped(self):\n"
                "        pass\n")
            (tests_dir / "test_other.py").write_text(
                "import unittest\n\n\n"
                "class T(unittest.TestCase):\n"
                "    def test_ok(self):\n"
                "        pass\n")
            script = ("import importlib.util, pathlib, sys\n"
                      f"sys.path.insert(0, {str(ROOT / 'scripts/quality')!r})\n"
                      "spec = importlib.util.spec_from_file_location('quality', %r)\n"
                      "quality = importlib.util.module_from_spec(spec)\n"
                      "spec.loader.exec_module(quality)\n"
                      "sys.exit(quality.run_self_tests(pathlib.Path(%r), sys.argv[1]))\n"
                      % (str(ROOT / "scripts/quality/quality.py"), str(root)))
            proc = subprocess.run([sys.executable, "-c", script, "self-selector"],
                                  capture_output=True, text=True, timeout=120)
            self.assertEqual(proc.returncode, 1, proc.stderr)
            self.assertIn("skipped test(s) rejected", proc.stderr)

    def test_self_gate_allows_class_skip_beside_passing_test_and_rejects_all_skipped(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            tests_dir = root / quality.SELF_TESTS_DIR
            tests_dir.mkdir(parents=True)
            (tests_dir / "test_critical_scope.py").write_text(
                "import unittest\nclass T(unittest.TestCase):\n    def test_ok(self): pass\n")
            (tests_dir / "test_other.py").write_text(
                "import unittest\n\n"
                "class SkippedClass(unittest.TestCase):\n"
                "    @classmethod\n"
                "    def setUpClass(cls): raise unittest.SkipTest('optional fixture')\n"
                "    def test_unused(self): pass\n\n"
                "class RunningClass(unittest.TestCase):\n"
                "    def test_ok(self): pass\n"
                "    def test_subtests(self):\n"
                "        for i in (1, 2):\n"
                "            with self.subTest(skip=i):\n"
                "                self.skipTest('skipped subtest')\n"
                "        with self.subTest(ok=True):\n"
                "            self.assertTrue(True)\n")
            script = ("import importlib.util, pathlib, sys\n"
                      f"sys.path.insert(0, {str(ROOT / 'scripts/quality')!r})\n"
                      "spec = importlib.util.spec_from_file_location('quality', %r)\n"
                      "quality = importlib.util.module_from_spec(spec)\n"
                      "spec.loader.exec_module(quality)\n"
                      "sys.exit(quality.run_self_tests(pathlib.Path(%r), sys.argv[1]))\n"
                      % (str(ROOT / "scripts/quality/quality.py"), str(root)))
            partial = subprocess.run([sys.executable, "-c", script, "self"],
                                     capture_output=True, text=True, timeout=120)
            self.assertEqual(partial.returncode, 0, partial.stderr)
            (tests_dir / "test_other.py").write_text(
                "import unittest\n"
                "class AllSkipped(unittest.TestCase):\n"
                "    @unittest.skip('none ran')\n"
                "    def test_one(self): pass\n")
            all_skipped = subprocess.run([sys.executable, "-c", script, "self"],
                                         capture_output=True, text=True, timeout=120)
            self.assertEqual(all_skipped.returncode, 1, all_skipped.stderr)
            self.assertIn("all 1 test(s) were skipped", all_skipped.stderr)


class MakefileRecipeTests(unittest.TestCase):
    def setUp(self):
        self.makefile = (ROOT / "Makefile").read_text(encoding="utf-8")

    def recipe(self, target):
        return self.makefile.split(target + ":")[1].split("\n\n")[0]

    def test_self_recipe_no_longer_discovers_the_selector_suite(self):
        recipe = self.recipe("_quality-self")
        self.assertIn("quality.py self-tests self\n", recipe)
        self.assertNotIn("discover -s scripts/quality/tests", recipe)
        self.assertNotIn("self-selector", recipe)

    def test_selector_target_runs_the_selector_partition(self):
        recipe = self.recipe("_quality-self-selector")
        self.assertEqual(recipe.strip(), "python3 scripts/quality/quality.py self-tests self-selector")

    def test_profile_target_exposes_selector(self):
        line = next((l for l in self.makefile.splitlines()
                     if l.startswith("quality-fast ")), "")
        words = {w.rstrip(":") for w in line.split()}
        self.assertIn("quality-self-selector", words)


if __name__ == "__main__":
    unittest.main()
