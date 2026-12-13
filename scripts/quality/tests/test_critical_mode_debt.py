# SPDX-License-Identifier: Apache-2.0
"""Differential seed-gate controls for critical package debt."""
import argparse
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'go_policy'))
import critical
import critical_scope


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
        legacy = [{'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                   'start': 2, 'end': 4, 'hash': 'legacy'}]
        self.assertEqual(critical.seed_debt_status([]), 'unassessed_legacy_debt')
        covered = {'build_tags': 'linux', 'usable_profile': True,
                   'failing_functions': [], 'unassessed_functions': []}
        missing = {'build_tags': 'windows', 'usable_profile': False,
                   'failing_functions': [], 'unassessed_functions': ['Legacy']}
        self.assertEqual(critical.seed_debt_status([covered, missing]),
                         'unassessed_legacy_debt')

    def test_run_package_reports_no_target_mode_without_unassessed_legacy_debt(self):
        legacy = {'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                  'start': 2, 'end': 4, 'hash': 'legacy'}
        changed = {'file': 'pkg/gateway/changed.go', 'name': 'Changed',
                   'start': 2, 'end': 4, 'hash': 'changed'}
        config = {'build_tags': [''], 'mutation_qualified_packages': [],
                  'budget': {'schema_version': 1,
                             'seconds_per_package': dict(critical.APPROVED_BUDGET)}}
        with tempfile.TemporaryDirectory() as tmp:
            root, out = Path(tmp), Path(tmp) / 'out'
            out.mkdir()

            def active_functions(_root, _package, _functions, _tags, target, _deadline):
                (target / 'package.json').write_text(
                    '{"GoFiles":["legacy.go","changed.go"]}')
                return [changed]

            with mock.patch.object(critical, 'active_functions',
                                   side_effect=active_functions), \
                    mock.patch.object(critical, 'run_selected_mode',
                                      return_value={'status': 'not_applicable',
                                                    'reason': 'no selected function'}), \
                    mock.patch.object(critical, 'fuzz_targets', return_value=[]), \
                    mock.patch.dict(critical.scope.LEGACY_DEBT,
                                    {'pkg/gateway': [legacy]}):
                result = critical.run_package(root, 'pkg/gateway', [changed], config,
                                              out, 'unused')

        report = result['seed_debt']
        self.assertEqual(report['status'], 'not_applicable_no_fuzz_targets')
        self.assertEqual(report['unassessed_modes'], [])
        self.assertEqual(report['modes'][0]['state'], 'no_fuzz_targets')
        self.assertEqual(report['failures'], [])

    def test_run_package_mixed_modes_excludes_uncompiled_legacy_file(self):
        legacy = {'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                  'start': 2, 'end': 4, 'hash': 'legacy'}
        changed = {'file': 'pkg/gateway/changed.go', 'name': 'Changed',
                   'start': 2, 'end': 4, 'hash': 'changed'}
        config = {'build_tags': ['legacy', 'modern'],
                  'mutation_qualified_packages': [],
                  'budget': {'schema_version': 1,
                             'seconds_per_package': dict(critical.APPROVED_BUDGET)}}
        with tempfile.TemporaryDirectory() as tmp:
            root, out = Path(tmp), Path(tmp) / 'out'
            out.mkdir()

            def active_functions(_root, _package, _functions, tags, target, _deadline):
                files = (['legacy.go', 'changed.go'] if tags == 'legacy'
                         else ['modern.go'])
                (target / 'package.json').write_text('{"GoFiles":' +
                                                     json.dumps(files) + '}')
                return [changed] if tags == 'legacy' else []

            def run_mode(kind, _root, _package, _selected, tags, target, _deadline,
                         _gremlins, _qualified, _override=None):
                if kind == 'fuzz' and tags == 'legacy':
                    (target / 'fuzz-seeds.cover').write_text('mode: set\n')
                    return {'status': 'passed'}
                return {'status': 'not_applicable', 'reason': 'no selected function'}

            with mock.patch.object(critical, 'active_functions',
                                   side_effect=active_functions), \
                    mock.patch.object(critical, 'run_mode', side_effect=run_mode), \
                    mock.patch.object(critical, 'fuzz_targets', return_value=['FuzzLegacy']), \
                    mock.patch.dict(critical.scope.LEGACY_DEBT,
                                    {'pkg/gateway': [legacy]}):
                result = critical.run_package(root, 'pkg/gateway', [changed], config,
                                              out, 'unused')

        report = result['seed_debt']
        self.assertEqual(report['status'], 'unassessed_legacy_debt')
        self.assertEqual(report['unassessed_modes'], ['legacy'])
        self.assertEqual([mode['state'] for mode in report['modes']],
                         ['applicable_missing_profile_or_rows',
                          'not_compiled_no_relevant_legacy_debt'])
        self.assertEqual(report['modes'][1]['unassessed_functions'], [])

    def test_run_package_covered_and_no_target_modes_are_not_globally_clean(self):
        a = {'file': 'pkg/gateway/a.go', 'name': 'LegacyA',
             'start': 2, 'end': 4, 'hash': 'a'}
        b = {'file': 'pkg/gateway/b.go', 'name': 'LegacyB',
             'start': 2, 'end': 4, 'hash': 'b'}
        changed = {'file': 'pkg/gateway/changed.go', 'name': 'Changed',
                   'start': 2, 'end': 4, 'hash': 'changed'}
        config = {'build_tags': ['a', 'b'], 'mutation_qualified_packages': [],
                  'budget': {'schema_version': 1,
                             'seconds_per_package': dict(critical.APPROVED_BUDGET)}}
        with tempfile.TemporaryDirectory() as tmp:
            root, out = Path(tmp), Path(tmp) / 'out'
            out.mkdir()

            def active(_root, _package, _functions, tags, target, _deadline):
                (target / 'package.json').write_text(json.dumps(
                    {'GoFiles': [tags + '.go', 'changed.go']}))
                return [changed]

            def run_mode(kind, _root, _package, _selected, tags, target, _deadline,
                         _gremlins, _qualified, _override=None):
                if kind == 'fuzz' and tags == 'a':
                    (target / 'fuzz-seeds.cover').write_text(
                        'mode: set\nexample/pkg/gateway/a.go:2.1,3.2 1 1\n')
                return {'status': 'passed' if tags == 'a' else 'not_applicable'}

            with mock.patch.object(critical, 'active_functions', side_effect=active), \
                    mock.patch.object(critical, 'run_mode', side_effect=run_mode), \
                    mock.patch.object(critical, 'fuzz_targets', return_value=[]), \
                    mock.patch.dict(critical.scope.LEGACY_DEBT, {'pkg/gateway': [a, b]}):
                report = critical.run_package(root, 'pkg/gateway', [changed], config,
                                              out, 'unused')['seed_debt']

        self.assertEqual(report['status'], 'mixed_assessed_and_no_fuzz_targets')
        self.assertEqual(report['unassessed_modes'], [])
        self.assertEqual(report['failures'], [])
        mode_a, mode_b = report['modes']
        self.assertEqual((mode_a['state'], mode_a['compiled_functions'],
                          mode_a['excluded_functions']), ('assessed', [a], [b]))
        self.assertEqual((mode_b['state'], mode_b['status'], mode_b['compiled_functions'],
                          mode_b['excluded_functions']), ('no_fuzz_targets', 'not_applicable', [b], [a]))
        self.assertEqual(mode_b['unassessed_functions'], [])
        missing = dict(mode_a, state='applicable_missing_profile_or_rows', usable_profile=False)
        uncovered = dict(mode_a, failing_functions=[{'function': 'LegacyA'}])
        self.assertEqual(critical.seed_debt_status([missing, mode_b]),
                         'unassessed_legacy_debt')
        self.assertEqual(critical.seed_debt_status([uncovered, mode_b]),
                         'non_blocking_legacy_debt')

    def test_mode_classification_does_not_relax_strict_fuzz_verdict(self):
        changed = {'file': 'pkg/gateway/changed.go', 'name': 'Changed',
                   'start': 2, 'end': 4, 'hash': 'changed', 'seed': True}
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp)
            with mock.patch.object(critical, 'fuzz_targets', return_value=['FuzzChanged']), \
                    mock.patch.object(critical, 'fuzz',
                                      side_effect=ValueError('seed blocks are not covered')):
                with self.assertRaisesRegex(ValueError, 'seed blocks are not covered'):
                    critical.run_mode('fuzz', Path(tmp), 'pkg/gateway', [changed],
                                      'mode', target, 9999999999, 'unused', False)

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

    def test_changed_body_is_differentially_selected(self):
        path = 'pkg/gateway/gateway.go'
        row = {'name': 'Handle', 'hash': 'new', 'file': path, 'start': 1, 'end': 2}
        current, old = mock.Mock(files={path: {}}), mock.Mock(files={path: {}})
        current.functions.return_value = [row]
        old.functions.return_value = [dict(row, hash='old')]
        selection = critical.conservative.Selection('pkg/gateway')
        critical.conservative.match_functions(old, current, selection)
        rows = list(selection.rows.values())
        self.assertEqual([row['name'] for row in rows], ['Handle'])
        critical_scope.record_legacy_debt(
            'pkg/gateway', [{'file': 'pkg/gateway/gateway.go', 'name': 'Handle',
                             'hash': 'new'}], rows)
        self.assertEqual(critical_scope.LEGACY_DEBT['pkg/gateway'], [])

    def test_invalid_git_base_fails_closed_before_output_creation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, output = Path(tmp) / 'repo', Path(tmp) / 'report'
            root.mkdir()
            args = argparse.Namespace(root=root, output=output, base='invalid-base',
                                      gremlins='/not-used')
            with mock.patch.object(critical.source, 'git',
                                   side_effect=subprocess.CalledProcessError(128, ['git'])):
                with self.assertRaises(subprocess.CalledProcessError):
                    critical.run(args)
            self.assertFalse(output.exists())


if __name__ == '__main__':
    unittest.main()
