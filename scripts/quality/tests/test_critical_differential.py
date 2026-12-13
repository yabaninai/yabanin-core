# SPDX-License-Identifier: Apache-2.0
"""Differential seed-gate controls for critical package debt."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

QUALITY = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(QUALITY / 'go_policy'))
import critical

PACKAGE = 'pkg/gateway'
UNEXERCISED = 'func Unexercised(n int) int { return n + 1 }\n'
FUZZ = '''package gateway
import ("flag"; "testing")
func FuzzAnchor(f *testing.F) {
    if flag.Lookup("test.fuzz").Value.String() != "" { f.Fatal("seed replay fixture") }
    f.Add(1)
    f.Fuzz(func(t *testing.T, n int) { if Anchor(n) != n { t.Fatal(n) } })
}
'''


class DifferentialSeedControls(unittest.TestCase):
    def test_uncovered_untouched_function_is_reported_as_nonblocking_debt(self):
        legacy = {'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                  'start': 2, 'end': 4, 'hash': 'legacy'}
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / 'seed.cover'
            profile.write_text('mode: set\n'
                               'example/pkg/gateway/legacy.go:2.1,3.2 1 0\n')
            report = critical.seed_debt_report(profile, [legacy], '')
        self.assertEqual(report['status'], 'non_blocking_legacy_debt')
        self.assertEqual(report['failing_functions'][0]['function'], 'Legacy')

    def test_fully_covered_profile_is_usable_debt_evidence(self):
        legacy = {'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                  'start': 2, 'end': 4, 'hash': 'legacy'}
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / 'seed.cover'
            profile.write_text('mode: set\n'
                               'example/pkg/gateway/legacy.go:2.1,3.2 1 1\n')
            report = critical.seed_debt_report(profile, [legacy], 'linux')
        self.assertTrue(report['usable_profile'])
        self.assertEqual(report['failing_functions'], [])
        self.assertEqual(critical.seed_debt_status([report]),
                         'no_uncovered_legacy_debt')

    def test_absent_or_partial_profile_evidence_stays_unassessed(self):
        self.assertEqual(critical.seed_debt_status([]), 'unassessed_legacy_debt')
        self.assertEqual(critical.seed_debt_status([{'applicable': False}]),
                         'not_applicable_no_fuzz_profile')
        covered = {'build_tags': 'linux', 'usable_profile': True,
                   'failing_functions': [], 'unassessed_functions': []}
        missing = {'build_tags': 'windows', 'usable_profile': False,
                   'failing_functions': [], 'unassessed_functions': ['Legacy']}
        self.assertEqual(critical.seed_debt_status([covered, missing]),
                         'unassessed_legacy_debt')

    def test_empty_function_profile_rows_are_not_clean_evidence(self):
        legacy = {'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                  'start': 2, 'end': 4, 'hash': 'legacy'}
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / 'seed.cover'
            profile.write_text('mode: set\n'
                               'example/pkg/gateway/other.go:2.1,3.2 1 1\n')
            report = critical.seed_debt_report(profile, [legacy], 'linux')
        self.assertFalse(report['usable_profile'])
        self.assertEqual(report['unassessed_functions'], ['Legacy'])
        self.assertEqual(report['status'], 'unassessed_legacy_debt')
        self.assertEqual(critical.seed_debt_status([report]),
                         'unassessed_legacy_debt')

    def test_touched_function_seed_failure_still_blocks(self):
        touched = {'file': 'pkg/gateway/changed.go', 'name': 'Changed',
                   'start': 2, 'end': 4, 'hash': 'new'}
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / 'seed.cover'
            profile.write_text('mode: set\n'
                               'example/pkg/gateway/changed.go:2.1,3.2 1 0\n')
            with self.assertRaisesRegex(ValueError, 'do not cover'):
                critical.results.seed_coverage(profile, [touched])

    def test_new_function_seed_failure_still_blocks(self):
        added = {'file': 'pkg/gateway/new.go', 'name': 'Added',
                 'start': 2, 'end': 4, 'hash': 'added'}
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / 'seed.cover'
            profile.write_text('mode: set\n')
            with self.assertRaisesRegex(ValueError, 'do not cover'):
                critical.results.seed_coverage(profile, [added])


class CriticalGateSubprocessControls(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix='critical-diff-')
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.env = dict(os.environ, PYTHONDONTWRITEBYTECODE='1', GOENV='off',
                        GOWORK='off', GOFLAGS='', GOMAXPROCS='2', GOPROXY='off')
        for key in ('QUALITY_BASE', 'CRITICAL_GO_SCOPE', 'CRITICAL_SCOPE_SELECTOR',
                    critical.SEED_OVERRIDE_ENV, 'MAKEFLAGS', 'MAKEFILES', 'GNUMAKEFLAGS'):
            self.env.pop(key, None)
        self.install_entrypoints()
        (self.root / '.gitignore').write_text('/artifacts/\n')
        (self.root / 'go.mod').write_text('module example.test/critical\n\ngo 1.27.4\n')
        self.pkg = self.root / PACKAGE
        self.pkg.mkdir(parents=True)
        self.fn = self.pkg / 'unguarded.go'
        self.fn.write_text('package gateway\n' + UNEXERCISED)
        (self.pkg / 'anchor.go').write_text('package gateway\nfunc Anchor(n int) int { return n }\n')
        (self.pkg / 'anchor_test.go').write_text(FUZZ)
        self.call('git', 'init', '-q', check=True)
        self.base = self.commit('baseline')

    def install_entrypoints(self):
        dest = self.root / 'scripts/quality'
        shutil.copytree(QUALITY / 'go_policy', dest / 'go_policy',
                        ignore=shutil.ignore_patterns('__pycache__'))
        for name in ('quality.py', 'commands.py'):
            shutil.copy2(QUALITY / name, dest)
        shutil.copy2(QUALITY.parents[1] / 'Makefile', self.root)
        self.gremlins = (os.environ.get('GREMLINS_BIN') or shutil.which('gremlins')
                         or str(Path.home() / 'go/bin/gremlins'))

    def call(self, *argv, env=None, check=False):
        return subprocess.run(argv, cwd=self.root, capture_output=True, text=True,
                              env=dict(self.env, **(env or {})), check=check, timeout=10)

    def commit(self, message):
        self.call('git', 'add', '-A', check=True)
        self.call('git', '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid',
                  '-c', 'core.hooksPath=/dev/null', '-c', 'commit.gpgSign=false',
                  'commit', '-qm', message, check=True)
        return self.call('git', 'rev-parse', 'HEAD', check=True).stdout.strip()

    def make_gate(self, *settings, env=None):
        return self.call('make', 'analyze-critical-go', 'GREMLINS_BIN=' + self.gremlins,
                         *settings, env=env)

    def evidence(self, pattern):
        paths = list((self.root / 'artifacts/quality').glob(pattern))
        self.assertEqual(len(paths), 1, paths)
        return json.loads(paths[0].read_text())

    def assert_seed_failure(self, result, name):
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        report = self.evidence('critical-go-*/report.json')
        self.assertEqual(report['status'], 'failed', report)
        self.assertIn('do not cover', report['error'])
        self.assertIn(name, report['error'])
        return report

    def test_make_requires_base_even_for_committed_changes(self):
        self.fn.write_text('package gateway\n' + UNEXERCISED.replace('+ 1', '+ 2'))
        self.commit('change an unexercised function')
        for settings in ((), ('QUALITY_BASE=',)):
            with self.subTest(settings=settings):
                result = self.make_gate(*settings)
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn('requires QUALITY_BASE', result.stderr)

    def test_quality_runner_forwards_resolved_base_over_environment(self):
        self.fn.write_text('package gateway\n' + UNEXERCISED.replace('+ 1', '+ 2'))
        head = self.commit('change an unexercised function')
        self.call('git', 'checkout', '-qb', 'alternate', self.base, check=True)
        self.fn.write_text('package gateway\n' + UNEXERCISED.replace('+ 1', '+ 2'))
        self.commit('same body on a diverged branch')
        self.call('git', 'checkout', '-q', '--detach', head, check=True)
        result = self.call(sys.executable, 'scripts/quality/quality.py', 'run', 'critical-go',
                           '--base', 'alternate', env={'QUALITY_BASE': 'HEAD',
                                                       'MAKEFLAGS': 'GREMLINS_BIN=' + self.gremlins})
        report = self.assert_seed_failure(result, 'Unexercised')
        self.assertEqual(report['base'], self.base)
        self.assertEqual(self.evidence('*/manifest.json')['base'], self.base)
        self.assertEqual([row['name'] for row in report['packages'][PACKAGE]['functions']],
                         ['Unexercised'])

    def test_full_profile_audits_untouched_functions_across_packages(self):
        (self.pkg / 'ignored.go').write_text('//go:build ignore\n\npackage gateway\nfunc Ignored() {}\n')
        other = self.root / 'pkg/rbac'
        other.mkdir()
        (other / 'other.go').write_text('package rbac\nfunc Other() int { return 3 }\n')
        self.commit('add active and inactive inventory')
        # Run the actual critical leaf with the full profile context; other leaves are unrelated.
        result = self.call(sys.executable, '-c',
                           'import sys; sys.path.insert(0, "scripts/quality"); import quality; '
                           'raise SystemExit(quality.run(quality.repository(), ["critical-go"], ["full"], 10))',
                           env={'MAKEFLAGS': 'GREMLINS_BIN=' + self.gremlins})
        report = self.assert_seed_failure(result, 'Unexercised')
        self.assertEqual(report['scope'], 'full')
        self.assertIsNone(report['base'])
        self.assertEqual({row['name'] for row in report['packages'][PACKAGE]['functions']},
                         {'Anchor', 'Unexercised'})
        self.assertEqual([row['name'] for row in report['packages']['pkg/rbac']['functions']], ['Other'])

    def test_full_audit_refuses_differential_override(self):
        result = self.make_gate('CRITICAL_GO_SCOPE=full', 'QUALITY_BASE=' + self.base,
                                env={critical.SEED_OVERRIDE_ENV: self.base})
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('Full critical audit does not allow', result.stderr)

    def test_invalid_git_base_fails_before_output_creation(self):
        result = self.make_gate('QUALITY_BASE=missing-commit')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('rev-parse', result.stderr)
        self.assertFalse((self.root / 'artifacts/quality').exists())

    def test_moving_to_active_file_demands_seed_coverage(self):
        self.fn.rename(self.pkg / 'moved.go')
        self.assert_seed_failure(self.make_gate('QUALITY_BASE=' + self.base), 'Unexercised')

    def assert_excluded_move(self, file):
        result = self.make_gate('QUALITY_BASE=' + self.base)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn('Critical function excluded from build mode', result.stderr)
        self.assertIn(file + ':Unexercised', result.stderr)

    def test_moving_to_windows_file_fails_closed(self):
        self.fn.rename(self.pkg / 'moved_windows.go')
        self.assert_excluded_move('moved_windows.go')

    def test_moving_to_inactive_tagged_file_fails_closed(self):
        (self.pkg / 'moved.go').write_text('//go:build ignore\n\n' + self.fn.read_text())
        self.fn.unlink()
        self.assert_excluded_move('moved.go')

    def test_adding_inactive_constraint_in_place_fails_closed(self):
        self.fn.write_text('//go:build ignore\n\n' + self.fn.read_text())
        self.assert_excluded_move(self.fn.name)

    def test_moving_to_tagged_mode_cannot_hide_loss_in_default_mode(self):
        config_path = self.root / 'scripts/quality/go_policy/critical.json'
        config = json.loads(config_path.read_text())
        config['build_tags'] = ['', 'special']
        config_path.write_text(json.dumps(config))
        (self.pkg / 'special.go').write_text('//go:build special\n\n' + self.fn.read_text())
        self.fn.unlink()
        self.assert_excluded_move('special.go')

    def test_true_deletion_is_not_exclusion(self):
        (self.pkg / 'anchor_test.go').unlink()
        base = self.commit('baseline without a fuzz target')
        self.fn.unlink()
        result = self.make_gate('QUALITY_BASE=' + base)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        report = self.evidence('critical-go-*/report.json')
        self.assertEqual(report['status'], 'passed')
        self.assertEqual([row['name'] for row in report['packages'][PACKAGE]['functions']], ['Anchor'])

    def test_legacy_name_only_rename_demands_seed_coverage(self):
        self.fn.write_text(self.fn.read_text().replace('Unexercised', 'Renamed'))
        result = self.make_gate('QUALITY_BASE=' + self.base, env={'CRITICAL_SCOPE_SELECTOR': 'legacy'})
        self.assert_seed_failure(result, 'Renamed')

    def test_zero_selected_rows_keep_unassessed_debt_without_fuzz_profile(self):
        self.fn.write_text('// A comment does not touch either function.\n' + self.fn.read_text())
        result = self.make_gate('QUALITY_BASE=' + self.base)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        report = self.evidence('critical-go-*/report.json')
        self.assertEqual(report['status'], 'not_applicable')
        entry = report['packages'][PACKAGE]
        self.assertEqual(entry['functions'], [])
        debt = entry['checks']['seed_debt']
        self.assertEqual({row['name'] for row in debt['functions']}, {'Anchor', 'Unexercised'})
        self.assertEqual(debt['status'], 'unassessed_legacy_debt')
        self.assertEqual(debt['failures'], [])
        self.assertEqual(debt['unassessed_modes'], [''])
        self.assertFalse(list(self.root.glob('artifacts/quality/**/fuzz-seeds.cover')))


if __name__ == '__main__':
    unittest.main()
