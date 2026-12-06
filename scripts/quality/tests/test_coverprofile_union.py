# SPDX-License-Identifier: Apache-2.0
"""Controls for the strict set-mode coverprofile parser and its block union."""
from fractions import Fraction
import errno
import hashlib
import io
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import tracemalloc
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'go_policy'))
import critical_results as results

A = ('pkg/a.go', 3, 20, 4, 10, 1)
B = ('pkg/a.go', 4, 10, 6, 5, 5)
C = ('pkg/a.go', 7, 13, 8, 4, 2)
D = ('pkg/b.go', 1, 12, 2, 3, 1)
BLOCKS = (A, B, C, D)
ROW = 'pkg/a.go:3.20,4.10 1 1'
# Hand-written parse of cover(hits=(0,)): block A hit once, every other block unhit.
PARSED_HIT_A = {('pkg/a.go', 3, 20, 4, 10): (1, 1), ('pkg/a.go', 4, 10, 6, 5): (5, 0),
                ('pkg/a.go', 7, 13, 8, 4): (2, 0), ('pkg/b.go', 1, 12, 2, 3): (1, 0)}
SOURCE = '''package sign

func Sign(n int) string {
	if n < 0 {
		return "negative"
	}
	return "nonnegative"
}
'''
SIGN = 'example.test/sign/sign.go'
# Hand-counted blocks of Sign: the condition, the negative return, the nonnegative return.
SPANS = ('4.2,4.11', '5.3,6.1', '7.2,7.22')
TESTS = '''package sign

import "testing"

func TestSignPositive(t *testing.T) { Sign(1) }

func FuzzSign(f *testing.F) {
	f.Add(-1)
	f.Fuzz(func(t *testing.T, n int) { Sign(n) })
}
'''
EMPTY_SOURCE = '''package empty

func Flag(ok bool) int {
	if ok {
	}
	return 1
}
'''
EMPTY_TESTS = '''package empty

import "testing"

func TestFlagSet(t *testing.T) { Flag(true) }

func FuzzFlag(f *testing.F) {
	f.Add(false)
	f.Fuzz(func(t *testing.T, ok bool) { Flag(ok) })
}
'''
EMPTY = 'example.test/sign/empty/flag.go'


def raw_counts(profile):
    """(statements, count) per raw profile row, split without the parser under test."""
    rows = []
    for line in profile.read_text().splitlines()[1:]:
        _, statements, count = line.rsplit(' ', 2)
        rows.append((int(statements), int(count)))
    return rows


def provenance(**changes):
    binding = {'source_sha256': 'a1' * 32, 'package': 'pkg/a', 'build_mode': 'default',
               'go_version': 'go1.27.4', 'cover_mode': 'set'}
    binding.update(changes)
    return binding


def cover(blocks=BLOCKS, hits=()):
    """Canonical set-mode profile text hitting exactly the listed block positions."""
    rows = ['mode: set']
    for index, (file, sl, sc, el, ec, num_stmt) in enumerate(blocks):
        rows.append(f'{file}:{sl}.{sc},{el}.{ec} {num_stmt} {int(index in hits)}')
    return '\n'.join(rows) + '\n'


def entry(binding, profile):
    payload = profile.encode('utf-8') if isinstance(profile, str) else profile
    return {'provenance': binding, 'profile': payload}


def union(unit_profile, seed_profile, blocks=BLOCKS, **changes):
    """Union of two profiles under one binding that both profiles also claim."""
    binding = provenance(**changes)
    return results.union_block_hits(unit=entry(binding, unit_profile),
                                    seed=entry(binding, seed_profile),
                                    expected_blocks=blocks, provenance=binding)


def real_profile(*counts):
    """Raw lines of a real Sign profile whose blocks carry the listed counts."""
    return ['mode: set'] + [f'{SIGN}:{span} 1 {count}' for span, count in zip(SPANS, counts)]


class ReadSpy:
    """A read-only byte stream recording the size of every read its caller asks for."""

    def __init__(self, data):
        self.stream = io.BytesIO(data)
        self.sizes = []

    def __enter__(self):
        return self

    def __exit__(self, *exc_info):
        return False

    def read(self, size=-1):
        self.sizes.append(size)
        return self.stream.read(size)


class FailingRead:
    """An opened stream whose read() fails after the open succeeded."""

    def __enter__(self):
        return self

    def __exit__(self, *exc_info):
        return False

    def read(self, size=-1):
        raise OSError(errno.EIO, 'Input/output error')


class RawPath:
    """A path-like object whose fspath is bytes; open() reads it like a str path."""

    def __init__(self, data):
        self.data = data

    def __fspath__(self):
        return self.data


class SwappingPath:
    """A path-like object resolving to each of its paths in turn, the last one ever after."""

    def __init__(self, *paths):
        self.paths = list(paths)

    def __fspath__(self):
        return self.paths.pop(0) if len(self.paths) > 1 else self.paths[0]


class ParserControls(unittest.TestCase):

    def assertRejected(self, profile, **bounds):
        data = profile if isinstance(profile, bytes) else profile.encode('utf-8')
        with self.assertRaises(ValueError):
            results.parse_coverprofile(data, **bounds)

    def test_unicode_digits_are_not_ascii_digits(self):
        for digit in ('٣', '²', '１'):
            self.assertRejected(cover(hits=(0,)).replace(':3.20,', ':' + digit + '.20,'))
            self.assertRejected(cover(hits=(0,)).replace(' 1 1\n', ' ' + digit + ' 1\n', 1))
            self.assertRejected(cover(hits=(0,)).replace(' 1 1\n', ' 1 ' + digit + '\n', 1))

    def test_only_lf_or_crlf_ends_a_line(self):
        for separator in ('\r', '\x0b', '\x0c', '\x1c', '\x85', '\u2028', '\u2029'):
            self.assertRejected('mode: set' + separator + ROW + '\n')
            self.assertRejected('mode: set\npkg/a.go:3.20,4.10 1' + separator + '1\n')
            self.assertRejected('mode: set\npkg/a' + separator + '.go:3.20,4.10 1 1\n')

    def test_lone_cr_at_eof_does_not_end_a_line(self):
        good = cover(hits=(0,))
        for profile in ('mode: set\r', good[:-1] + '\r', 'mode: set\n' + ROW + '\r'):
            with self.subTest(profile=profile):
                self.assertRejected(profile)

    def test_crlf_and_unterminated_last_record_are_accepted(self):
        # The expectation is the hand-written map, not this parser's own output:
        # a parser that erased every hit would otherwise agree with itself.
        crlf = cover(hits=(0,)).replace('\n', '\r\n').encode('utf-8')
        self.assertEqual(results.parse_coverprofile(crlf), PARSED_HIT_A)
        self.assertEqual(results.parse_coverprofile(cover(hits=(0,)).rstrip('\n').encode('utf-8')),
                         PARSED_HIT_A)

    def test_numbers_are_canonical_positive_uint32(self):
        far = 'pkg/a.go:4294967295.1,4294967295.4294967295 4294967295 1\n'
        blocks = results.parse_coverprofile(('mode: set\n' + far).encode('utf-8'))
        self.assertEqual(list(blocks), [('pkg/a.go', 4294967295, 1, 4294967295, 4294967295)])
        for number in ('4294967296', '0', '01', '+1', '9' * 11, '9' * 5000):
            self.assertRejected('mode: set\npkg/a.go:' + number + '.1,2.1 1 1\n')
        # Only coordinates must be positive: a statement count is canonical 0 or more.
        for number in ('4294967296', '01', '+1', '-1', '9' * 11, '9' * 5000):
            self.assertRejected('mode: set\npkg/a.go:1.1,2.1 ' + number + ' 1\n')

    def test_set_mode_counts_are_exactly_zero_or_one(self):
        for count in ('2', '-1', '+1', '01', '1.0', '1 1', ' '):
            self.assertRejected('mode: set\n' + ROW[:-1] + count + '\n')

    def test_coordinates_are_positive_and_ordered(self):
        zero_width = results.parse_coverprofile(('mode: set\npkg/a.go:3.20,3.20 1 1\n').encode('utf-8'))
        self.assertEqual(len(zero_width), 1)
        for span in ('0.20,4.10', '3.0,4.10', '3.20,4.0', '3.20,5.0',
                     '4.10,3.20', '3.20,3.10', '3.20,2.30'):
            self.assertRejected('mode: set\npkg/a.go:' + span + ' 1 1\n')

    def test_file_names_may_hold_spaces_colons_and_backslashes(self):
        # Go's reader (golang.org/x/tools/cover profile.go, parseLine) takes the last
        # separators from the right, so whatever precedes them is a literal name.
        rows = ['mode: set', 'pkg/a b.go:3.20,4.10 1 1', r'C:\work\a.go:1.1,2.2 1 0',
                r'pkg/a\:b.go:5.1,5.9 1 0', 'pkg/a.go:3.20,4.10 1 1', 'pkg/a.go:3.20,10.2 1 0']
        self.assertEqual(results.parse_coverprofile(('\n'.join(rows) + '\n').encode('utf-8')), {
            ('pkg/a b.go', 3, 20, 4, 10): (1, 1), ('C:\\work\\a.go', 1, 1, 2, 2): (1, 0),
            ('pkg/a\\:b.go', 5, 1, 5, 9): (1, 0), ('pkg/a.go', 3, 20, 4, 10): (1, 1),
            ('pkg/a.go', 3, 20, 10, 2): (1, 0)})
        spaced = ('pkg/a b.go', 3, 20, 4, 10, 1)
        report = union(cover((spaced,), hits=(0,)), cover((spaced,)), blocks=(spaced,))
        self.assertEqual(report['blocks'], [
            {'file': 'pkg/a b.go', 'start_line': 3, 'start_col': 20, 'end_line': 4,
             'end_col': 10, 'num_stmt': 1, 'unit': 1, 'seed': 0}])

    def test_header_is_a_strict_set_mode_line(self):
        for header in ('', 'mode: count\n', 'mode: atomic\n', 'mode: set \n', 'mode:  set\n',
                       'mode: setX\n', 'mode: set\r', ROW + '\n', '\ufeffmode: set\n',
                       'mode: set\nmode: set\n'):
            self.assertRejected(header + ROW + '\n')
        # A header alone is a well-formed profile without blocks; an empty stream is not.
        self.assertEqual(results.parse_coverprofile(b'mode: set\n'), {})

    def test_garbage_lines_are_rejected(self):
        good = cover(hits=(0, 1))
        for bad in (good.replace('\n', '\n\n'), good + '\n', good + 'garbage\n',
                    good + ROW + ' 1\n', good + ' \n'):
            self.assertRejected(bad)
        # A complete record with a trailing space fails as that record, not as a later one.
        with self.assertRaisesRegex(ValueError, 'Malformed coverprofile block: ' + repr(ROW + ' ')):
            results.parse_coverprofile(good.replace(ROW + '\n', ROW + ' \n').encode('utf-8'))

    def test_duplicate_block_is_rejected(self):
        # A repeated block is an error even when it repeats the same count.
        for extra in (ROW + '\n', 'pkg/a.go:3.20,4.10 1 0\n'):
            self.assertRejected(cover(hits=(0,)) + extra)

    def test_invalid_utf8_is_rejected(self):
        for name in (b'\xff', b'\xc0\x80', b'\xed\xa0\x80'):
            self.assertRejected(b'mode: set\npkg/' + name + b'.go:3.20,4.10 1 1\n')

    def test_control_characters_in_file_names_are_rejected(self):
        # Every C0, DEL and C1 code point: str.isspace() reports only a few of them.
        for code in (*range(0x20), *range(0x7f, 0xa0)):
            control = chr(code)
            for name in (control + 'pkg/a.go', 'pkg/a' + control + '.go', 'pkg/a.go' + control):
                with self.subTest(code=hex(code), name=name):
                    self.assertRejected('mode: set\n' + name + ':3.20,4.10 1 1\n')

    def test_bounds_are_enforced(self):
        data = cover(hits=(0,)).encode('utf-8')
        longest = max(map(len, data.split(b'\n')))
        exact = results.parse_coverprofile(data, max_bytes=len(data), max_lines=5,
                                           max_line_bytes=longest)
        self.assertEqual(len(exact), 4)
        with self.assertRaisesRegex(ValueError, 'byte bound'):
            results.parse_coverprofile(data, max_bytes=len(data) - 1)
        with self.assertRaisesRegex(ValueError, 'line bound'):
            results.parse_coverprofile(data, max_lines=4)
        with self.assertRaisesRegex(ValueError, 'line bound'):
            results.parse_coverprofile(data, max_line_bytes=longest - 1)

    def test_memoryview_is_read_as_its_bytes_and_bounded_by_them(self):
        view = memoryview(b'\xff' + cover(hits=()).encode('utf-8') + b'\xff')[1:-1]
        self.assertEqual(results.parse_coverprofile(view), {
            ('pkg/a.go', 3, 20, 4, 10): (1, 0), ('pkg/a.go', 4, 10, 6, 5): (5, 0),
            ('pkg/a.go', 7, 13, 8, 4): (2, 0), ('pkg/b.go', 1, 12, 2, 3): (1, 0)})
        # 36 bytes, whole uint32 items: len() counts a quarter of the bytes.
        wide = memoryview(b'mode: set\npkg/aaaa.go:3.20,4.10 1 1\n').cast('I')
        self.assertEqual((len(wide), wide.nbytes), (9, 36))
        self.assertEqual(results.parse_coverprofile(wide), {('pkg/aaaa.go', 3, 20, 4, 10): (1, 1)})
        with self.assertRaisesRegex(ValueError, 'byte bound'):
            results.parse_coverprofile(wide, max_bytes=35)

    def test_oversized_memory_input_is_rejected_before_it_is_copied(self):
        limit = 1 << 16
        oversized = bytearray(limit * 16)
        payloads = (bytearray(oversized), memoryview(oversized))
        tracemalloc.start()
        self.addCleanup(tracemalloc.stop)
        for payload in payloads:
            with self.subTest(kind=type(payload).__name__):
                tracemalloc.reset_peak()
                with self.assertRaisesRegex(ValueError, 'byte bound'):
                    results.parse_coverprofile(payload, max_bytes=limit)
                # Tracing began after the payloads existed, so the peak is the call's own.
                self.assertLess(tracemalloc.get_traced_memory()[1], len(oversized) // 2)

    def test_file_path_profile_reads_like_bytes(self):
        data = cover(hits=(0,)).encode('utf-8')
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'unit.cover'
            path.write_bytes(data)
            spy = ReadSpy(data)
            with mock.patch('builtins.open', return_value=spy):
                self.assertEqual(results.parse_coverprofile(path), PARSED_HIT_A)
            self.assertEqual(results.parse_coverprofile(str(path)), PARSED_HIT_A)
            # One read of max_bytes + 1: a reader going to EOF asks for -1 instead.
            self.assertEqual(spy.sizes, [results.MAX_PROFILE_BYTES + 1])
            spy = ReadSpy(data)
            with (mock.patch('builtins.open', return_value=spy),
                  self.assertRaisesRegex(ValueError, 'unit.cover.*byte bound')):
                results.parse_coverprofile(path, max_bytes=len(data) - 1)
            self.assertEqual(spy.sizes, [len(data)])
            for payload in (None, 7, []):
                with self.assertRaises(ValueError):
                    results.parse_coverprofile(payload)

    def test_the_checked_path_is_the_one_opened(self):
        # Mutant: open() given the original object. A path-like resolving to another path
        # after the NUL check would then have that second path opened unchecked.
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'unit.cover'
            path.write_bytes(cover(hits=(0,)).encode('utf-8'))
            good, nul = str(path), str(path) + '\0'
            opener = mock.Mock(wraps=open)
            with mock.patch('builtins.open', opener):
                self.assertEqual(results.parse_coverprofile(SwappingPath(good, nul)), PARSED_HIT_A)
                # The path with the NUL is refused before any open, whichever one comes next.
                with self.assertRaisesRegex(ValueError, 'embedded null byte'):
                    results.parse_coverprofile(SwappingPath(nul, good))
            self.assertEqual(opener.call_args_list, [mock.call(good, 'rb')])

    def test_invalid_bound_overrides_are_rejected_before_anything_is_read(self):
        # A negative size reads a path to its end, a float leaked TypeError, and a bool is not an int.
        bad = [(name, phrase, value) for name, phrase, values in (
            ('max_bytes', 'byte bound', (-2, 42.0, float('nan'), float('inf'), True, False, '16',
                                         None, results.MAX_PROFILE_BYTES + 1)),
            ('max_lines', 'line bound', (-1, 1.0, float('nan'), True, 8.0,
                                         results.MAX_PROFILE_LINES + 1)),
            ('max_line_bytes', 'line byte bound', (-1, 8192.0, float('inf'), True, b'8',
                                                   results.MAX_LINE_BYTES + 1)))
            for value in values]
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'unit.cover'
            for name, phrase, value in bad:
                opener = mock.Mock()
                with (self.subTest(bound=name, value=value),
                      mock.patch('builtins.open', opener),
                      self.assertRaisesRegex(ValueError, 'unit.cover.*' + phrase + ' must be an int')):
                    results.parse_coverprofile(path, **{name: value})
                opener.assert_not_called()
        # Zero is a valid bound: nothing non-empty fits it and the file is opened for one byte.
        data = cover(hits=(0,)).encode('utf-8')
        for payload in (data, memoryview(data)):
            with self.assertRaisesRegex(ValueError, 'byte bound'):
                results.parse_coverprofile(payload, max_bytes=0, max_lines=0, max_line_bytes=0)
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'unit.cover'
            path.write_bytes(data)
            spy = ReadSpy(data)
            with (mock.patch('builtins.open', return_value=spy),
                  self.assertRaisesRegex(ValueError, 'byte bound')):
                results.parse_coverprofile(path, max_bytes=0, max_lines=0, max_line_bytes=0)
            self.assertEqual(spy.sizes, [1])

    def test_rejected_profile_errors_name_the_profile(self):
        partial = cover(hits=(1,)).replace('pkg/a.go:7.13,8.4 2 0\n', '')
        named = r"seed coverprofile '.*seed\.cover'"
        with tempfile.TemporaryDirectory() as temp:
            seed, unit = Path(temp) / 'seed.cover', Path(temp) / 'unit.cover'
            seed.write_bytes(('mode: set\n' + ROW[:-2]).encode('utf-8'))
            with self.assertRaisesRegex(ValueError, named + ': Malformed coverprofile block'):
                union(cover(hits=(0, 2)), seed)
            with self.assertRaisesRegex(ValueError, named + ': Coverprofile exceeds the 8 byte bound'):
                results.parse_coverprofile(seed, label='seed', max_bytes=8)
            seed.write_bytes(partial.encode('utf-8'))
            with self.assertRaisesRegex(ValueError, named + ' omits expected blocks'):
                union(cover(hits=(0, 2)), seed)
            unit.write_bytes(b'mode: set\n')
            with self.assertRaisesRegex(ValueError, r"unit coverprofile '.*unit\.cover' is empty"):
                union(unit, cover(hits=(1,)))
        # An in-memory profile is named by its kind instead of a path.
        with self.assertRaisesRegex(ValueError, 'seed in-memory coverprofile omits expected blocks'):
            union(cover(hits=(0, 2)), partial)

    def test_post_open_io_error_stays_oserror_and_names_the_path(self):
        with tempfile.TemporaryDirectory() as temp:
            path = Path(temp) / 'seed.cover'
            with mock.patch('builtins.open', return_value=FailingRead()):
                with self.assertRaises(OSError) as through_union:
                    union(cover(hits=(0, 2)), path)
                with self.assertRaises(OSError) as direct:
                    results.parse_coverprofile(path)
            # The original OSError object: category, errno and message are kept, only the path is added.
            for caught in (through_union, direct):
                self.assertIs(type(caught.exception), OSError)
                self.assertEqual((caught.exception.errno, caught.exception.strerror),
                                 (errno.EIO, 'Input/output error'))
                self.assertIn(str(path), str(caught.exception))

    def test_unreadable_path_raises_oserror(self):
        # Unreadable paths stay OSError as in every profile reader here;
        # only content is a ValueError.
        with tempfile.TemporaryDirectory() as temp:
            with self.assertRaises(FileNotFoundError):
                results.parse_coverprofile(Path(temp) / 'missing.cover')
            with self.assertRaises(OSError):
                results.parse_coverprofile(Path(temp))


class UnionControls(unittest.TestCase):

    def test_union_keeps_each_kind_hit_and_exact_ratios(self):
        report = union(cover(hits=(0, 2)), cover(hits=(1,)))
        self.assertEqual(report['blocks'], [
            {'file': 'pkg/a.go', 'start_line': 3, 'start_col': 20, 'end_line': 4,
             'end_col': 10, 'num_stmt': 1, 'unit': 1, 'seed': 0},
            {'file': 'pkg/a.go', 'start_line': 4, 'start_col': 10, 'end_line': 6,
             'end_col': 5, 'num_stmt': 5, 'unit': 0, 'seed': 1},
            {'file': 'pkg/a.go', 'start_line': 7, 'start_col': 13, 'end_line': 8,
             'end_col': 4, 'num_stmt': 2, 'unit': 1, 'seed': 0},
            {'file': 'pkg/b.go', 'start_line': 1, 'start_col': 12, 'end_line': 2,
             'end_col': 3, 'num_stmt': 1, 'unit': 0, 'seed': 0}])
        self.assertEqual(report['uncovered_blocks'], [report['blocks'][3]])
        self.assertEqual((report['total_blocks'], report['covered_blocks']), (4, 3))
        self.assertEqual((report['unit_covered_blocks'], report['seed_covered_blocks']), (2, 1))
        self.assertEqual((report['total_statements'], report['covered_statements']), (9, 8))
        self.assertEqual(report['block_coverage'], Fraction(3, 4))
        self.assertEqual(report['statement_coverage'], Fraction(8, 9))
        self.assertEqual(report['provenance'], provenance())
        listed = [list(block) for block in BLOCKS]
        self.assertEqual(union(cover(hits=(0, 2)), cover(hits=(1,)), blocks=listed), report)

    def test_weighted_statement_coverage_is_not_block_coverage(self):
        # Only seeds reach the 5-statement block: 8/9 of statements against 3/4 of blocks.
        report = union(cover(hits=(0, 2)), cover(hits=(1,)))
        self.assertGreater(report['statement_coverage'], report['block_coverage'])
        unit_only = union(cover(hits=(0, 2)), cover(hits=()))
        seed_only = union(cover(hits=()), cover(hits=(1,)))
        self.assertEqual(unit_only['block_coverage'], Fraction(1, 2))
        self.assertEqual(unit_only['statement_coverage'], Fraction(3, 9))
        self.assertEqual(seed_only['block_coverage'], Fraction(1, 4))
        self.assertEqual(seed_only['statement_coverage'], Fraction(5, 9))
        self.assertEqual([row['start_line'] for row in unit_only['uncovered_blocks']], [4, 1])
        self.assertEqual(unit_only['uncovered_blocks'][0]['num_stmt'], 5)
        self.assertEqual([row['start_line'] for row in seed_only['uncovered_blocks']], [3, 7, 1])

    def test_union_order_is_deterministic(self):
        report = union(cover(hits=(0, 2)), cover(hits=(1,)))
        shuffled = tuple(reversed(BLOCKS))
        self.assertEqual(union(cover(shuffled, (1, 3)), cover(shuffled, (2,)), blocks=shuffled),
                         report)
        self.assertEqual(union(cover(hits=(0, 2)), cover(hits=(1,))), report)

    def test_profile_without_the_verified_binding_is_rejected(self):
        # A same-width source edit keeps every coordinate but changes the digest.
        stale = {'source_sha256': 'b2' * 32, 'package': 'pkg/other', 'build_mode': 'race',
                 'go_version': 'go1.26.0', 'cover_mode': 'count'}
        recorded = [provenance(**{field: value}) for field, value in stale.items()]
        recorded += [provenance(build_mode=7), provenance(package=None), [provenance()]]
        for binding in recorded:
            with self.subTest(binding=binding), self.assertRaisesRegex(ValueError, 'provenance'):
                results.union_block_hits(unit=entry(provenance(), cover(hits=(0, 2))),
                                         seed=entry(binding, cover(hits=(1,))),
                                         expected_blocks=BLOCKS, provenance=provenance())

    def test_empty_inventory_and_empty_profile_are_rejected(self):
        with self.assertRaisesRegex(ValueError, 'inventory is empty'):
            union(cover(hits=(0, 2)), cover(hits=(1,)), blocks=())
        with self.assertRaisesRegex(ValueError, 'seed in-memory coverprofile is empty'):
            union(cover(hits=(0, 2)), 'mode: set\n')

    def test_omitted_expected_block_is_rejected(self):
        partial = cover(hits=(1,)).replace('pkg/a.go:7.13,8.4 2 0\n', '')
        with self.assertRaisesRegex(ValueError, 'omits expected blocks'):
            union(cover(hits=(0, 2)), partial)
        # Matching omissions in both profiles are no evidence of completeness either.
        with self.assertRaisesRegex(ValueError, 'unit in-memory coverprofile omits expected blocks'):
            union(partial, partial)
        # Only a sample of the missing keys is rendered, followed by how many more there are.
        wide = tuple(('pkg/f%d.go' % index, 1, 1, 2, 1, 1) for index in range(6))
        with self.assertRaises(ValueError) as caught:
            union(cover(hits=(0, 2)), cover(hits=(1,)), blocks=BLOCKS + wide)
        self.assertTrue(str(caught.exception).endswith(' and 1 more'), str(caught.exception))
        self.assertNotIn('pkg/f5.go', str(caught.exception))

    def test_zero_statement_blocks_keep_their_hit_and_weigh_nothing(self):
        # Go gives an empty body a counter with zero statements (cmd/cover addCounters).
        empty = ('pkg/a.go', 5, 3, 6, 1, 0)
        self.assertEqual(results.parse_coverprofile(cover((empty,), hits=(0,)).encode('utf-8')),
                         {('pkg/a.go', 5, 3, 6, 1): (0, 1)})
        hit, unhit = cover((A, empty), hits=(0, 1)), cover((A, empty), hits=(0,))
        report = union(hit, unhit, blocks=(A, empty))
        self.assertEqual([(row['num_stmt'], row['unit'], row['seed']) for row in report['blocks']],
                         [(1, 1, 1), (0, 1, 0)])
        self.assertEqual((report['total_statements'], report['covered_statements']), (1, 1))
        self.assertEqual((report['block_coverage'], report['statement_coverage']),
                         (Fraction(1), Fraction(1)))
        report = union(unhit, unhit, blocks=(A, empty))
        self.assertEqual((report['block_coverage'], report['statement_coverage']),
                         (Fraction(1, 2), Fraction(1)))
        self.assertEqual([row['num_stmt'] for row in report['uncovered_blocks']], [0])
        # Nothing to weigh: the statement ratio is None rather than a division by zero.
        report = union(cover((empty,)), cover((empty,)), blocks=(empty,))
        self.assertEqual((report['total_statements'], report['covered_statements'],
                          report['block_coverage'], report['statement_coverage']),
                         (0, 0, Fraction(0), None))

    def test_all_unhit_profiles_are_a_valid_zero_coverage_report(self):
        report = union(cover(), cover())
        self.assertEqual((report['total_blocks'], report['covered_blocks'],
                          report['unit_covered_blocks'], report['seed_covered_blocks']), (4, 0, 0, 0))
        self.assertEqual(report['uncovered_blocks'], report['blocks'])
        self.assertEqual((report['block_coverage'], report['statement_coverage']),
                         (Fraction(0), Fraction(0)))

    def test_inventory_is_bounded_before_it_is_indexed(self):
        seen = []

        # Bounded on purpose: with the cap patched small, the eighth entry is refused unindexed,
        # and a regression shows as a wrong count instead of an endless loop.
        def stream():
            for index in range(50):
                seen.append(index)
                yield ('pkg/f%d.go' % index, 1, 1, 2, 1, 1)

        with mock.patch.object(results, 'MAX_PROFILE_LINES', 8), \
                self.assertRaisesRegex(ValueError, '7 block bound'):
            results.expected_block_index(stream())
        self.assertEqual(seen, list(range(8)))
        # Mutant: a cap off by one toward refusal. Exactly the cap is accepted.
        with mock.patch.object(results, 'MAX_PROFILE_LINES', 8):
            self.assertEqual(len(results.expected_block_index(
                [('pkg/g%d.go' % index, 1, 1, 2, 1, 1) for index in range(7)])), 7)
        longest = 'x' * results.MAX_NAME_BYTES
        self.assertEqual(len(results.expected_block_index([(longest, 1, 1, 2, 1, 1)])), 1)
        # A lone surrogate (mutant: no UTF-8 size check) is refused like an overlong name.
        for name in ('x' * (results.MAX_NAME_BYTES + 1), 'é' * (results.MAX_NAME_BYTES // 2 + 1),
                     '\ud800'):
            with self.subTest(length=len(name)), self.assertRaises(ValueError) as caught:
                results.expected_block_index([(name, 1, 1, 2, 1, 1)])
            # The refusal is bounded too: the long name is not copied into the message.
            self.assertLess(len(str(caught.exception)), 200)

    def test_wrong_shape_inventory_is_rejected_without_rendering_it(self):
        huge = 'pkg/' + 'x' * (results.MAX_LINE_BYTES * 2)
        with self.assertRaises(ValueError) as caught:
            results.expected_block_index([(huge, 1, 1)])
        self.assertLess(len(str(caught.exception)), 200)

    def test_oversized_wrong_type_values_are_refused_without_being_rendered(self):
        # Mutant: repr() of the rejected value. Each refusal below would then build a
        # 1 MiB message from the 1 MiB bytes, allocating it before anyone reads it.
        huge = b'x' * (1 << 20)
        long_mode = 'c' * (1 << 20)
        # Mutant: a rejected path or label rendered whole, or cut without the marker that says
        # so. open() itself refuses a path that holds NUL, given as str, Path or bytes; a label
        # is whatever string its caller passes.
        as_str = 'x' * (1 << 20) + '\0'
        as_path, as_bytes = Path(as_str), RawPath(as_str.encode('ascii'))
        long_label = 'L' * (1 << 20)
        cut_path = "'" + 'x' * 125 + "...': embedded null byte"
        refusals = (
            ('name', lambda: results.expected_block_index([(huge, 1, 1, 2, 1, 1)]), '<bytes>'),
            ('coordinate', lambda: results.expected_block_index([('pkg/a.go', huge, 1, 2, 1, 1)]),
             '<bytes>'),
            ('num_stmt', lambda: results.expected_block_index([('pkg/a.go', 1, 1, 2, 1, huge)]),
             '<bytes>'),
            ('bound', lambda: results.parse_coverprofile(b'mode: set\n', max_bytes=huge), '<bytes>'),
            # Mutant: a rejected mode rendered whole, or cut without the marker that says so.
            ('cover_mode', lambda: union(cover(hits=(0, 2)), cover(hits=(1,)), cover_mode=long_mode),
             'Unsupported cover mode: ' + 'c' * 61 + '...'),
            ('str path', lambda: results.parse_coverprofile(as_str), cut_path),
            ('Path', lambda: results.parse_coverprofile(as_path), cut_path),
            ('bytes path', lambda: results.parse_coverprofile(as_bytes), 'b' + cut_path),
            ('label', lambda: results.parse_coverprofile(b'mode: set\nx\n', label=long_label),
             'L' * 29 + '... in-memory coverprofile'))
        tracemalloc.start()
        self.addCleanup(tracemalloc.stop)
        for where, refuse, rendered in refusals:
            with self.subTest(where=where):
                tracemalloc.reset_peak()
                with self.assertRaises(ValueError) as caught:
                    refuse()
                # Tracing began after `huge` and `long_mode` existed, so the peak is the refusal's.
                self.assertLess(tracemalloc.get_traced_memory()[1], len(huge) // 2)
                self.assertIn(rendered, str(caught.exception))
                self.assertLess(len(str(caught.exception)), 200)

    def test_oversized_binding_is_refused_without_being_copied(self):
        # Mutant: keys collected into a set, or a value trimmed before it is inspected. Each
        # refusal below would then allocate in proportion to the binding before its message.
        padding = ' ' * (1 << 20)
        refusals = (
            ('padded cover_mode', provenance(cover_mode=padding + 'c' * (1 << 20) + ' '),
             'Unsupported cover mode: ' + ' ' * 61 + '...'),
            ('padded digest', provenance(source_sha256=padding + 'x' * (1 << 20) + ' '),
             'Provenance source_sha256 must be 64 lowercase hex digits'),
            ('oversized mapping', {index: None for index in range(1 << 18)},
             'Provenance must define exactly ' + ', '.join(results.PROVENANCE_FIELDS)))
        tracemalloc.start()
        self.addCleanup(tracemalloc.stop)
        for where, binding, message in refusals:
            with self.subTest(where=where):
                tracemalloc.reset_peak()
                with self.assertRaises(ValueError) as caught:
                    results.union_block_hits(unit=entry(binding, b''), seed=entry(binding, b''),
                                             expected_blocks=BLOCKS, provenance=binding)
                self.assertEqual(str(caught.exception), message)
                # Tracing began after the bindings existed, so the peak is the refusal's own,
                # and 64 KiB is far below any copy of a 1 MiB value or a 262,144-key mapping.
                self.assertLess(tracemalloc.get_traced_memory()[1], 64 * 1024)
                self.assertLess(len(message), 200)

    def test_blocks_missing_from_the_inventory_are_rejected(self):
        extra = cover(hits=(0, 2)) + 'pkg/a.go:20.1,21.2 1 0\n'
        # Mutant: the profile kind dropped from the diagnostic. Either kind can be at fault.
        cases = ((cover(hits=(0, 2)), cover(hits=(1,)), (A, B), 'unit'),
                 (extra, cover(hits=(1,)), BLOCKS, 'unit'),
                 (cover(hits=(0, 2)), extra, BLOCKS, 'seed'))
        for unit_profile, seed_profile, blocks, kind in cases:
            with self.subTest(kind=kind, blocks=len(blocks)), self.assertRaisesRegex(
                    ValueError, kind + ' in-memory coverprofile has unexpected blocks'):
                union(unit_profile, seed_profile, blocks=blocks)

    def test_statement_count_mismatch_is_rejected(self):
        heavier = cover(hits=(1,)).replace('4.10,6.5 5 1', '4.10,6.5 6 1')
        with self.assertRaisesRegex(ValueError, 'seed in-memory coverprofile statement count'):
            union(cover(hits=(0, 2)), heavier)
        with self.assertRaisesRegex(ValueError, 'unit in-memory coverprofile statement count'):
            union(cover(hits=(0, 2)), cover(hits=(1,)),
                  blocks=(A, ('pkg/a.go', 4, 10, 6, 5, 6), C, D))

    def test_invalid_inventory_blocks_are_rejected(self):
        # bool is an int subclass: True survives isinstance and range checks wherever 1 is valid.
        for blocks in ((A, B, C, D, A), (A, B[:5], C, D), (A, B + (1,), C, D),
                       (A, 'pkg/a.go', C, D), (A, None, C, D), None, 7,
                       (A, (None, 4, 10, 6, 5, 5), C, D), (A, (b'pkg/a.go', 4, 10, 6, 5, 5), C, D),
                       (A, B, C, ('pkg/b.go', True, 12, 2, 3, 1)),
                       (A, B, C, ('pkg/b.go', 1, 12, 2, 3, True)),
                       (A, ('pkg/a.go', 4.0, 10, 6, 5, 5), C, D),
                        (A, ('pkg/a.go', '4', 10, 6, 5, 5), C, D),
                        (A, ('pkg/a.go', 4, 10, 6, 5, -1), C, D),
                        (A, ('pkg/a.go', 4, 10, 6, 5, 4294967296), C, D)):
            with self.subTest(blocks=blocks), self.assertRaises(ValueError):
                union(cover(hits=(0, 2)), cover(hits=(1,)), blocks=blocks)

    def test_malformed_bindings_are_rejected(self):
        bad = [None, [], {**provenance(), 'extra': 'x'}, provenance(cover_mode='count')]
        for field in results.PROVENANCE_FIELDS:
            bad += [{key: value for key, value in provenance().items() if key != field},
                    provenance(**{field: ' '})]
            bad += [provenance(**{field: value}) for value in (None, 7, b'default', ['default'])]
        bad += [provenance(source_sha256=sha) for sha in ('a1' * 31, 'A1' * 32, 'g' * 64)]
        # A padded value is refused as it stands, never trimmed into a valid one.
        bad += [provenance(cover_mode=' set '), provenance(source_sha256=' ' + 'a1' * 32 + ' ')]
        for binding in bad:
            with self.subTest(binding=binding), self.assertRaises(ValueError):
                results.union_block_hits(unit=entry(binding, cover(hits=(0, 2))),
                                         seed=entry(binding, cover(hits=(1,))),
                                         expected_blocks=BLOCKS, provenance=binding)

    def test_unreadable_profile_path_is_an_oserror(self):
        with tempfile.TemporaryDirectory() as temp:
            with self.assertRaises(FileNotFoundError):
                union(cover(hits=(0, 2)), Path(temp) / 'missing.cover')

    def test_missing_profile_payload_or_entry_is_rejected(self):
        good = entry(provenance(), cover(hits=(1,)))
        for unit in ({'provenance': provenance(), 'profile': None},
                     {'provenance': provenance(), 'profile': 7}, None, (provenance(), b'')):
            with self.subTest(unit=unit), self.assertRaises(ValueError):
                results.union_block_hits(unit=unit, seed=good,
                                         expected_blocks=BLOCKS, provenance=provenance())


class RealGoControl(unittest.TestCase):
    """Real toolchain profiles: Sign(1) skips the negative return, the -1 seed the other."""

    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory(prefix='coverprofile-union-')
        cls.addClassCleanup(temp.cleanup)
        cls.root = Path(temp.name)
        cls.env = dict(os.environ, GOWORK='off', GOFLAGS='', GOTOOLCHAIN='local')
        version = cls.toolchain(['go', 'env', 'GOVERSION']).strip()
        (cls.root / 'go.mod').write_text('module example.test/sign\n\ngo ' + version[2:] + '\n')
        (cls.root / 'sign.go').write_text(SOURCE)
        (cls.root / 'sign_test.go').write_text(TESTS)
        cls.toolchain(['go', 'test', '-c', '-cover', '-covermode=set', '-o', 'sign.test', '.'])
        cls.unit = cls.recorded('^TestSignPositive$', 'unit.cover')
        cls.seed = cls.recorded('^FuzzSign$', 'seed.cover')
        cls.inventory = cls.recorded('^$', 'inventory.cover')
        cls.empty = cls.root / 'empty'
        cls.empty.mkdir()
        (cls.empty / 'flag.go').write_text(EMPTY_SOURCE)
        (cls.empty / 'flag_test.go').write_text(EMPTY_TESTS)
        cls.toolchain(['go', 'test', '-c', '-cover', '-covermode=set', '-o', 'empty.test', './empty'])
        cls.empty_unit = cls.recorded('^TestFlagSet$', 'empty-unit.cover', binary='empty.test')
        cls.empty_seed = cls.recorded('^FuzzFlag$', 'empty-seed.cover', binary='empty.test')
        cls.empty_inventory = cls.recorded('^$', 'empty-inventory.cover', binary='empty.test')

    @classmethod
    def toolchain(cls, argv):
        done = subprocess.run(argv, cwd=cls.root, env=cls.env, capture_output=True,
                              text=True, timeout=600)
        if done.returncode:
            raise AssertionError(f'{argv} exited {done.returncode}: {done.stderr[-800:]}')
        return done.stdout

    @classmethod
    def recorded(cls, pattern, name, binary='sign.test'):
        profile = cls.root / name
        cls.toolchain([str(cls.root / binary), '-test.run=' + pattern,
                       '-test.coverprofile=' + str(profile)])
        return profile

    def binding(self, *sources, package='example.test/sign'):
        sources = sources or ('go.mod', 'sign.go', 'sign_test.go')
        digest = hashlib.sha256()
        for name in sources:
            digest.update((self.root / name).read_bytes())
        version = self.toolchain(['go', 'env', 'GOVERSION']).strip()
        return {'source_sha256': digest.hexdigest(), 'package': package,
                'build_mode': 'default', 'go_version': version, 'cover_mode': 'set'}

    def trusted_blocks(self, profile):
        """Inventory rows split from the raw all-zero profile, not read by the parser under test."""
        rows = []
        for line in profile.read_text().splitlines()[1:]:
            location, statements, _ = line.split(' ')
            file, span = location.rsplit(':', 1)
            rows.append((file, *(int(number) for number in span.replace(',', '.').split('.')),
                         int(statements)))
        return rows

    def union(self, seed=None, seed_profile=None):
        binding = self.binding()
        # None alone means the recorded one: empty bytes or an empty binding are real arguments.
        seed = binding if seed is None else seed
        seed_profile = self.seed if seed_profile is None else seed_profile
        return results.union_block_hits(
            unit=entry(binding, self.unit), seed=entry(seed, seed_profile),
            expected_blocks=self.trusted_blocks(self.inventory), provenance=binding)

    def test_real_profiles_parse_to_the_hand_counted_blocks(self):
        for profile in (self.unit, self.seed, self.inventory):
            self.assertTrue(profile.read_bytes().startswith(b'mode: set\n'))
        # Sign(1) skips the negative return (line 5 to its brace); the -1 seed skips line 7.
        self.assertEqual(self.inventory.read_text().splitlines(), real_profile(0, 0, 0))
        self.assertEqual(self.unit.read_text().splitlines(), real_profile(1, 0, 1))
        self.assertEqual(self.seed.read_text().splitlines(), real_profile(1, 1, 0))
        self.assertEqual(results.parse_coverprofile(self.unit), {
            (SIGN, 4, 2, 4, 11): (1, 1), (SIGN, 5, 3, 6, 1): (1, 0), (SIGN, 7, 2, 7, 22): (1, 1)})

    def test_real_profiles_union_without_gaps(self):
        report = self.union()
        self.assertEqual(report['blocks'], [
            {'file': SIGN, 'start_line': 4, 'start_col': 2, 'end_line': 4, 'end_col': 11,
             'num_stmt': 1, 'unit': 1, 'seed': 1},
            {'file': SIGN, 'start_line': 5, 'start_col': 3, 'end_line': 6, 'end_col': 1,
             'num_stmt': 1, 'unit': 0, 'seed': 1},
            {'file': SIGN, 'start_line': 7, 'start_col': 2, 'end_line': 7, 'end_col': 22,
             'num_stmt': 1, 'unit': 1, 'seed': 0}])
        self.assertEqual(report['uncovered_blocks'], [])
        self.assertEqual((report['block_coverage'], report['statement_coverage']),
                         (Fraction(1), Fraction(1)))
        self.assertIs(type(report['statement_coverage']), Fraction)
        self.assertEqual((report['total_blocks'], report['unit_covered_blocks'],
                          report['seed_covered_blocks']), (3, 2, 2))
        self.assertEqual((report['total_statements'], report['covered_statements']), (3, 3))

    def test_real_empty_body_is_a_zero_statement_block(self):
        # Hand-counted: the `if` statement (1), its empty body (0) and `return 1` (1);
        # Flag(true) executes the empty body, the `false` seed corpus entry does not.
        self.assertEqual(raw_counts(self.empty_inventory), [(1, 0), (0, 0), (1, 0)])
        self.assertEqual(raw_counts(self.empty_unit), [(1, 1), (0, 1), (1, 1)])
        self.assertEqual(raw_counts(self.empty_seed), [(1, 1), (0, 0), (1, 1)])
        binding = self.binding('go.mod', 'empty/flag.go', 'empty/flag_test.go',
                               package='example.test/sign/empty')
        inventory = self.trusted_blocks(self.empty_inventory)
        self.assertTrue(all(block[0] == EMPTY for block in inventory))
        report = results.union_block_hits(
            unit=entry(binding, self.empty_unit), seed=entry(binding, self.empty_seed),
            expected_blocks=inventory, provenance=binding)
        self.assertEqual([(row['file'], row['num_stmt'], row['unit'], row['seed'])
                          for row in report['blocks']],
                         [(EMPTY, 1, 1, 1), (EMPTY, 0, 1, 0), (EMPTY, 1, 1, 1)])
        self.assertEqual((report['total_statements'], report['covered_statements']), (2, 2))
        self.assertEqual((report['block_coverage'], report['statement_coverage']),
                         (Fraction(1), Fraction(1)))
        # The seed run alone leaves the weightless block unhit: 2 of 3 blocks, 2 of 2 statements.
        report = results.union_block_hits(
            unit=entry(binding, self.empty_seed), seed=entry(binding, self.empty_inventory),
            expected_blocks=inventory, provenance=binding)
        self.assertEqual((report['block_coverage'], report['statement_coverage']),
                         (Fraction(2, 3), Fraction(1)))
        self.assertEqual([row['num_stmt'] for row in report['uncovered_blocks']], [0])

    def test_stale_seed_source_is_rejected_on_real_profiles(self):
        stale = dict(self.binding(), source_sha256='0' * 64)
        with self.assertRaisesRegex(ValueError, 'provenance'):
            self.union(seed=stale)

    def test_real_profiles_must_match_the_complete_inventory(self):
        lines = self.seed.read_bytes().splitlines(keepends=True)
        # Mutant: omission and addition confused. Each profile names its own diagnostic. The
        # rewritten seed is bytes, so it is the in-memory diagnostic, naming the one block.
        cases = ((b''.join(lines[:-1]),
                  r"seed in-memory coverprofile omits expected blocks: "
                  r"\[\('example\.test/sign/sign\.go', 7, 2, 7, 22\)\]"),
                 (self.seed.read_bytes() + b'sign.go:9.1,9.2 1 0\n',
                  r"seed in-memory coverprofile has unexpected blocks: \[\('sign\.go', 9, 1, 9, 2\)\]"))
        for seed_profile, diagnostic in cases:
            with self.subTest(diagnostic=diagnostic), self.assertRaisesRegex(ValueError, diagnostic):
                self.union(seed_profile=seed_profile)


if __name__ == '__main__':
    unittest.main()
