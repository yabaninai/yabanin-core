# SPDX-License-Identifier: Apache-2.0
"""Differential seed-gate controls for critical package debt."""
import argparse
from collections import Counter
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
        self.assertEqual(critical.seed_debt_status([legacy], [report]),
                         'no_uncovered_legacy_debt')

    def test_absent_or_partial_profile_evidence_stays_unassessed(self):
        legacy = [{'file': 'pkg/gateway/legacy.go', 'name': 'Legacy',
                   'start': 2, 'end': 4, 'hash': 'legacy'}]
        self.assertEqual(critical.seed_debt_status(legacy, []),
                         'not_applicable_no_fuzz_profile')
        covered = {'build_tags': 'linux', 'usable_profile': True,
                   'failing_functions': [], 'unassessed_functions': []}
        missing = {'build_tags': 'windows', 'usable_profile': False,
                   'failing_functions': [], 'unassessed_functions': ['Legacy']}
        self.assertEqual(critical.seed_debt_status(legacy, [covered, missing]),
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
        self.assertEqual(critical.seed_debt_status([legacy], [report]),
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
        current = {'pkg/gateway/gateway.go': [
            {'name': 'Handle', 'hash': 'new', 'start': 1, 'end': 2}]}
        rows = critical_scope.changed_rows(current, Counter({'old': 1}), False)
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
