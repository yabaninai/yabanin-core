# SPDX-License-Identifier: Apache-2.0
"""ProfileIndex regression and performance controls.

The index must return exactly the verdicts of the naive same-file scan
that preceded it: same_file matching, block spans, zero counts and
suffix twins behave identically, and lookups stay fast on profiles
where the naive per-query scan takes minutes.
"""
import random
import sys
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'go_policy'))
import critical_results


def naive_covered(row, rows):
    """Reference formula: the pre-index scan, word for word."""
    return any(critical_results.same_file(file, row['file'])
               and row['start'] <= line <= row['end'] and count > 0
               for file, line, count, _ in rows)


def block_profile(files, lines):
    """Profile of `files` files that each hold `lines` executed blocks."""
    return [('/repo/pkg%02d/file.go' % f, line, 1, '')
            for f in range(files) for line in range(1, lines + 1)]


def lookup_comparisons(rows, *queries):
    """(same_file calls, verdicts) of one fresh index serving the queries."""
    index = critical_results.ProfileIndex(rows)
    with mock.patch.object(critical_results, 'same_file',
                           wraps=critical_results.same_file) as rule:
        verdicts = [index.covered(*query) for query in queries]
    return rule.call_count, verdicts


ROWS = [
    ('/repo/pkg/a.go', 10, 3, '10.1,10.2 1 3'),
    ('/repo/pkg/a.go', 16, 0, '16.1,16.2 1 0'),
    ('/repo/pkg/b.go', 5, 2, '5.1,5.2 1 2'),
    ('other/other/pkg/a.go', 10, 7, '10.1,10.2 2 7'),
]


class ProfileIndexVerdictTests(unittest.TestCase):
    def test_literal_hand_computed_verdicts(self):
        """Expected results computed by hand from the fixture rows above."""
        index = critical_results.ProfileIndex(ROWS)
        self.assertIs(index.covered(9, 15, 'pkg/a.go'), True)
        self.assertIs(index.covered(16, 20, 'pkg/a.go'), False)
        self.assertIs(index.covered(5, 6, 'pkg/b.go'), True)
        self.assertIs(index.covered(5, 6, 'pkg/c.go'), False)
        self.assertIs(index.covered(1, 4, 'pkg/a.go'), False)
        self.assertIs(index.covered(11, 12, 'pkg/a.go'), False)
        # '/repo/pkg/a.go' does not end with '/other/pkg/a.go', so the
        # expected suffix twin is only the other/other copy.
        self.assertIs(index.covered(9, 15, 'other/pkg/a.go'), True)
        self.assertIs(naive_covered(
            {'file': 'other/pkg/a.go', 'start': 9, 'end': 15}, ROWS), True)
        # Naive iteration over the index sees the same blocks.
        self.assertEqual(sorted(index), sorted(ROWS))

    def test_block_covered_fast_path_matches_naive_rows(self):
        """critical_conservative.block_covered agrees on both containers."""
        import critical_conservative
        index = critical_results.ProfileIndex(ROWS)
        row = {'file': 'pkg/a.go', 'start': 9, 'end': 15}
        self.assertIs(critical_conservative.block_covered(row, index), True)
        self.assertIs(critical_conservative.block_covered(row, ROWS), True)
        row_zero = {'file': 'pkg/a.go', 'start': 16, 'end': 20}
        self.assertIs(critical_conservative.block_covered(row_zero, index), False)
        self.assertIs(critical_conservative.block_covered(row_zero, ROWS), False)

    def test_randomized_equivalence_with_naive_scan(self):
        """Seeded fixture: index verdicts equal the naive scan everywhere."""
        rng = random.Random(20261122)
        files = ['pkg/a.go', 'pkg/b.go', 'pkg/c.go']
        rows = []
        for name in files:
            for line in range(1, 400):
                if rng.random() < 0.3:
                    rows.append(('/repo/' + name, line,
                                 rng.choice([0, 0, 1, 2, 7]),
                                 str(line) + '.1,1.2 1 0'))
        rows.sort()
        index = critical_results.ProfileIndex(rows)
        for _ in range(400):
            start = rng.randint(1, 400)
            end = rng.randint(start, 400)
            expected_file = rng.choice(files + ['pkg/missing.go'])
            row = {'file': expected_file, 'start': start, 'end': end}
            self.assertEqual(index.covered(start, end, expected_file),
                             naive_covered(row, rows), row)


class ProfileIndexLookupCostTests(unittest.TestCase):
    def test_path_parsing_is_bounded_by_distinct_spellings(self):
        rows = [('/work/./cost/file.go', 4, 0, 'cold'),
                ('/work/cost/file.go', 5, 1, 'hit'),
                ('/work/other/notfile.go', 5, 1, 'miss')] * 8
        with mock.patch.object(critical_results, 'Path', wraps=Path) as parse:
            index = critical_results.ProfileIndex(rows)
            self.assertTrue(index.covered(5, 5, 'cost/file.go'))
            self.assertFalse(index.covered(4, 4, 'file.go'))
            self.assertFalse(index.covered(5, 5, 'ile.go'))
            self.assertEqual(index.matched_rows('file.go'), [rows[0], rows[1]] * 8)
        self.assertLessEqual(parse.call_count, 3)

    def test_index_lookup_performance_control(self):
        """3000 span queries over a 40k-row profile finish well bounded.

        Independent expected result: every even line carries count 1 in this
        fixture, so the full span of every file must return True; the same
        volume through the naive scan is the minutes-long path this gate
        hung on.
        """
        rng = random.Random(7)
        rows = []
        for f in range(1200):
            path = '/repo/bundle%03d/file%03d.go' % (f // 100, f)
            for line in range(1, 34):
                count = 1 if line % 2 == 0 else rng.choice([0, 0, 1, 3])
                rows.append((path, line, count, ''))
        rows.sort()
        index = critical_results.ProfileIndex(rows)
        started = time.monotonic()
        verdicts = [index.covered(
            1, 33, 'bundle%03d/file%03d.go' % (f // 100, f))
            for f in (rng.randint(0, 1199) for _ in range(3000))]
        elapsed = time.monotonic() - started
        self.assertEqual(verdicts, [True] * 3000)
        self.assertLess(elapsed, 10.0, 'index lookups took %.2fs' % elapsed)

    def test_lookup_comparisons_scale_with_files_not_rows(self):
        """Deterministic work oracle for the timed control, with no clock.

        Hand-counted: the first query for a file scans the profile's file
        buckets once, a repeat query for that file compares nothing, and
        rows per file never enter the count. A naive scan pays up to one
        comparison per profile row for each query.
        """
        first = (1, 5, 'pkg00/file.go')
        repeat = (2, 3, 'pkg00/file.go')
        other = (1, 5, 'pkg01/file.go')
        # (files, rows per file, same_file calls)
        for files, lines, calls in ((3, 5, 6), (6, 5, 12), (3, 50, 6)):
            with self.subTest(files=files, lines=lines):
                self.assertEqual(
                    lookup_comparisons(block_profile(files, lines),
                                       first, repeat, other),
                    (calls, [True, True, True]))


if __name__ == '__main__':
    unittest.main()
