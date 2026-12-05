# SPDX-License-Identifier: Apache-2.0
"""Validate real mutation and fuzz coverage against source-bound declarations."""
from fractions import Fraction
import heapq
import json
import math
import os
from pathlib import Path
import re


def same_file(actual, expected):
    actual = Path(actual).as_posix()
    return actual == expected or actual.endswith('/' + expected)


class ProfileIndex:
    """Precomputed per-file index over one coverage profile's blocks.

    Same-block verdicts, same semantics: queries that previously scanned
    every profile row now scan only the rows of files matching the same
    same_file rule, and the naive row iteration stays available so no
    consumer's result can change.
    """

    __slots__ = ('rows', '_by_file', '_matched', '_by_file_pos',
                 '_matched_rows')

    def __init__(self, rows):
        self.rows = list(rows)
        by_file = {}
        by_file_pos = {}
        for index, (file, line, count, _) in enumerate(self.rows):
            key = Path(file).as_posix()
            by_file.setdefault(key, []).append((line, count))
            by_file_pos.setdefault(key, []).append(index)
        self._by_file = by_file
        self._by_file_pos = by_file_pos
        self._matched = {}
        self._matched_rows = {}

    def __iter__(self):
        return iter(self.rows)

    def matched(self, expected):
        """(line, count) rows of every profile file matching expected."""
        entries = self._matched.get(expected)
        if entries is None:
            entries = []
            for actual, rows in self._by_file.items():
                if same_file(actual, expected):
                    entries.extend(rows)
            self._matched[expected] = entries
        return entries

    def matched_rows(self, expected):
        """Full profile rows of every file matching expected, row order.

        The naive full scans in in_span and uncovered_span keep the
        original row order (sorted() is stable and uncovered_span keeps
        source order), so this accessor must too: bucket positions are
        merged back into one ascending position list before lookup.
        """
        rows = self._matched_rows.get(expected)
        if rows is None:
            positions = []
            for actual, indexes in self._by_file_pos.items():
                if same_file(actual, expected):
                    positions.extend(indexes)
            positions.sort()
            rows = [self.rows[index] for index in positions]
            self._matched_rows[expected] = rows
        return rows

    def covered(self, start, end, expected):
        """Whether any matching file has an executed block inside the span."""
        return any(start <= line <= end and count > 0
                   for line, count in self.matched(expected))


def hits(row, file, line):
    return same_file(file, row['file']) and row['start'] <= line <= row['end']


def normalize_mutation_paths(files, package):
    if not package:
        return
    for file in files:
        name = Path(file['file_name'])
        if not name.is_absolute() and not name.as_posix().startswith(package + '/'):
            file['file_name'] = (Path(package) / name).as_posix()


def mutation_report(path, functions, package=None):
    report = json.loads(Path(path).read_text())
    if not isinstance(report.get('files'), list):
        raise ValueError('Mutation report lacks file results')
    normalize_mutation_paths(report['files'], package)
    checked = []
    for fn in functions:
        mutants = [m for f in report['files'] for m in f.get('mutations', [])
                   if hits(fn, f['file_name'], m['line'])]
        if not mutants:
            raise ValueError('No mutation exercises changed function: ' + fn['file'] + ':' + fn['name'])
        bad = [m for m in mutants if m.get('status') != 'KILLED']
        if bad:
            raise ValueError('Unproven mutation in ' + fn['file'] + ':' + fn['name'] + ': ' + str(bad[0]))
        checked.append({'file': fn['file'], 'function': fn['name'], 'killed': len(mutants)})
    return checked


def coverage_rows(path):
    rows = []
    for line in Path(path).read_text().splitlines()[1:]:
        match = re.fullmatch(r'(.+):(\d+)\.\d+,\d+\.\d+ (\d+) (\d+)', line)
        if not match:
            raise ValueError('Malformed seed coverage: ' + line)
        if int(match[3]) > 0:
            rows.append((match[1], int(match[2]), int(match[4])))
    return rows


def coverage_blocks(path):
    """All cover-profile blocks of a file, keeping unexecuted ones.

    Block-level verification needs the zero-count branches a rewrite no
    longer takes, so unlike coverage_rows nothing is dropped here.
    """
    blocks = []
    for line in Path(path).read_text().splitlines()[1:]:
        match = re.fullmatch(r'(.+):(\d+)\.(\d+),(\d+)\.(\d+) (\d+) (\d+)', line)
        if not match:
            raise ValueError('Malformed block coverage: ' + line)
        spec = match[2] + '.' + match[3] + ',' + match[4] + '.' + match[5]
        # match[6] counts statements of the block; match[7] its executions.
        blocks.append((match[1], int(match[2]), int(match[7]), spec))
    return blocks


def seed_coverage(path, functions):
    rows = coverage_rows(path)
    for fn in functions:
        counts = [count for file, line, count in rows if hits(fn, file, line)]
        if not counts or not all(count > 0 for count in counts):
            raise ValueError('Fuzz seeds do not cover every changed-function block: ' + fn['file'] + ':' + fn['name'])


def seed_coverage_report(path, functions):
    """Uncovered-block evidence per seed-demanding function, without verdicts.

    Mirrors the seed_coverage predicate exactly: a function fails when its
    span holds no stmts>0 profile block at all or any block the replay
    never executed. Blocks are identified by their full profile spec —
    start lines alone can collide between sibling blocks — so counts stay
    exact. A function whose span has no profile rows is reported with
    profile_rows: 0; reporting zero uncovered blocks with no profile
    evidence at all would not be a meaningful report. This parser keeps
    the statement counts that coverage_blocks drops so the predicate
    parity (stmts>0) is preserved. Used only by the Preview2 seed-block
    override to record what it deferred; the default verdict and error
    text stay untouched.
    """
    blocks = []
    for line in Path(path).read_text().splitlines()[1:]:
        match = re.fullmatch(r'(.+):(\d+)\.(\d+),(\d+)\.(\d+) (\d+) (\d+)', line)
        if not match:
            raise ValueError('Malformed block coverage: ' + line)
        spec = match[2] + '.' + match[3] + ',' + match[4] + '.' + match[5]
        blocks.append((match[1], int(match[2]), int(match[6]), int(match[7]), spec))
    failing = []
    for fn in functions:
        in_range = [(count, spec) for file, line, stmts, count, spec in blocks
                    if stmts > 0 and hits(fn, file, line)]
        uncovered = sorted(spec for count, spec in in_range if count == 0)
        if not in_range or uncovered:
            entry = {'file': fn['file'], 'function': fn['name'],
                     'uncovered_blocks': len(uncovered), 'blocks': uncovered}
            if not in_range:
                entry['profile_rows'] = 0
            failing.append(entry)
    return failing


def fuzz_executions(log):
    counts = re.findall(r'execs:\s*(\d+)', Path(log).read_text())
    if not counts or max(map(int, counts)) == 0:
        raise ValueError('Fuzz run has no confirmed executions: ' + str(log))
    return max(map(int, counts))


def baseline_retry_window(log):
    """Evidence-based bounded retry window for a baseline-only attempt.

    Projects the seed-corpus baseline cost from the LAST progress line
    (elapsed * total / completed) and sizes the whole retry at 1.25x that
    projected total plus a 2s margin, so the corpus finishes with headroom
    to generate real executions. Hand checks: 3s@78/288 -> 16s and
    12s@332/378 -> 20s (the f496f5d critical-go evidence shapes). A
    slow-first-seed shape — nothing completed but the engine visibly spent
    elapsed>0 — is valid too and gets the bounded fallback 2*elapsed + 2s
    (6s@0/25 -> 14s). Returns None when the evidence cannot support any
    estimate — no progress line, elapsed 0 with zero completed, zero or
    impossible totals — and such attempts earn no retry.
    """
    matches = re.findall(
        r'fuzz: elapsed: (\d+)s, gathering baseline coverage: (\d+)/(\d+) completed',
        Path(log).read_text())
    if not matches:
        return None
    elapsed, completed, total = (int(value) for value in matches[-1])
    if total <= 0:
        return None
    if completed <= 0:
        if elapsed <= 0:
            return None
        return max(1, 2 * elapsed + 2)
    if completed > total:
        return None
    projected = elapsed * total / completed
    return max(1, math.ceil(1.25 * projected + 2))


def baseline_only_fuzz_log(log):
    """True when a completed fuzz run never got past seed-corpus baseline.

    Matches exactly the evidence shape that earns the bounded retry: the
    engine printed baseline coverage gathering progress, finished PASS, and
    never confirmed a generated execution. Crashes, FAIL lines, build errors
    and printed zero-execution progress all fail this check and stay red.
    """
    text = Path(log).read_text()
    if 'FAIL' in text:
        return False
    if not re.search(r'^PASS$', text, flags=re.M):
        return False
    if not re.search(r'gathering baseline coverage:', text):
        return False
    return not re.search(r'execs:', text)


PROVENANCE_FIELDS = ('source_sha256', 'package', 'build_mode', 'go_version', 'cover_mode')
SUPPORTED_COVER_MODES = ('set',)
BLOCK_FIELDS = ('file', 'start_line', 'start_col', 'end_line', 'end_col')
UINT32_MAX = 0xFFFFFFFF
MAX_PROFILE_BYTES = 64 * 1024 * 1024
MAX_PROFILE_LINES = 1000000
MAX_LINE_BYTES = 8192
# A record is `name:l.c,l.c stmts count`; the widest canonical suffix leaves this much for the name.
MAX_NAME_BYTES = MAX_LINE_BYTES - len(b':4294967295.4294967295,4294967295.4294967295 4294967295 1')
# A rejected profile path and label are the caller's and may be huge: at most this many
# characters of each reach a diagnostic. 128 keeps an ordinary absolute path whole, and with
# the 32 of a label the refusal of such a path stays under 200 characters.
MAX_PATH_CHARS = 128
MAX_LABEL_CHARS = 32
MISMATCH_SAMPLE = 5
MODE_HEADER = 'mode: '
BYTE_BOUND_MESSAGE = 'Coverprofile exceeds the {} byte bound'
BLOCK_RECORD = re.compile(
    r'(.+):([0-9]+)\.([0-9]+),([0-9]+)\.([0-9]+) ([0-9]+) ([0-9]+)')


def coverprofile_bytes(profile, max_bytes=MAX_PROFILE_BYTES):
    """Raw bytes of a coverprofile given as bytes or a file, bounded before reading on.

    Malformed input raises ValueError; a path that cannot be read raises OSError.
    """
    max_bytes = checked_bound(max_bytes, MAX_PROFILE_BYTES, 'byte')
    if isinstance(profile, (bytes, bytearray, memoryview)):
        # A memoryview len() counts items, not bytes; the bound rejects before bytes() copies.
        size = profile.nbytes if isinstance(profile, memoryview) else len(profile)
        if size > max_bytes:
            raise ValueError(BYTE_BOUND_MESSAGE.format(max_bytes))
        return bytes(profile)
    if isinstance(profile, (str, os.PathLike)):
        # open() encodes a whole str path before it refuses a NUL in it: refuse such a path
        # here, before that copy, with the error open() would raise.
        path = os.fspath(profile)
        if path.find(b'\0' if isinstance(path, bytes) else '\0') >= 0:
            raise ValueError('embedded null byte')
        # The checked path is the one opened: a path-like must not resolve to another one.
        with open(path, 'rb') as stream:
            data = stream.read(max_bytes + 1)
    else:
        raise ValueError('Coverprofile must be bytes or a file path')
    if len(data) > max_bytes:
        raise ValueError(BYTE_BOUND_MESSAGE.format(max_bytes))
    return data


def coverprofile_lines(data, max_lines, max_line_bytes):
    """Decode profile lines one at a time under the line count and length bounds.

    Only LF ends a line; the CR right before that LF is dropped but still
    counts toward the line length bound. A final line without its LF is a
    complete record, while a lone CR, even at the end of the profile, or any
    other separator stays inside the line, where parsing rejects it; Go's
    line scanner would drop that final CR. UTF-8 sequences never contain LF
    or CR bytes, so decoding each line equals decoding the whole profile.
    """
    start, number = 0, 0
    while start < len(data):
        end = data.find(b'\n', start)
        terminated = end >= 0
        end = len(data) if not terminated else end
        number += 1
        if number > max_lines:
            raise ValueError('Coverprofile exceeds the ' + str(max_lines) + ' line bound')
        if end - start > max_line_bytes:
            raise ValueError('Coverprofile exceeds the ' + str(max_line_bytes) +
                             ' byte line bound')
        line = data[start:end]
        start = end + 1
        body = line[:-1] if terminated and line.endswith(b'\r') else line
        try:
            yield body.decode('utf-8')
        except UnicodeDecodeError as error:
            raise ValueError('Coverprofile line ' + str(number) + ' is not UTF-8') from error


def bounded_head(text, cap):
    """At most the first `cap` characters of a str or bytes, `...` standing for the rest.

    The length is read before anything is copied, so a huge input costs no more than `cap`.
    """
    if len(text) > cap:
        return text[:cap - 3] + (b'...' if isinstance(text, bytes) else '...')
    return text


def described(value):
    """A rejected argument for a message, short whatever the argument's size.

    Nothing of the value is copied before its size is known: an exact int of at
    most 64 bits is printed, anything else is named by its type alone.
    """
    if type(value) is int and value.bit_length() <= 64:
        return str(value)
    return '<' + bounded_head(type(value).__name__, 32) + '>'


def checked_bound(value, cap, name):
    """One bound override: an exact int from 0 to its hard cap; True is not a one-byte bound."""
    if type(value) is not int or not 0 <= value <= cap:
        raise ValueError('Coverprofile {} bound must be an int from 0 to {}: {}'.format(
            name, cap, described(value)))
    return value


def checked_bounds(max_bytes, max_lines, max_line_bytes):
    """The three bounds validated before anything is read or copied.

    Zero keeps every comparison strict, but a bool is not an int here and no
    override can raise a cap: a negative size would read a path to its end.
    """
    return [checked_bound(value, cap, name) for value, cap, name in (
        (max_bytes, MAX_PROFILE_BYTES, 'byte'), (max_lines, MAX_PROFILE_LINES, 'line'),
        (max_line_bytes, MAX_LINE_BYTES, 'line byte'))]


def profile_name(profile, label):
    """Which profile an error is about: its path, or the in-memory input and its label.

    The path and the label are the caller's and may be huge: a bounded head of each
    is all that is rendered.
    """
    label = bounded_head(label, MAX_LABEL_CHARS) if label else label
    if isinstance(profile, (str, os.PathLike)):
        # Cut before repr(), which would copy the whole path, and again after it, quotes and a
        # possible b prefix included: its escapes can make a short head long.
        head = bounded_head(os.fspath(profile), MAX_PATH_CHARS)
        path = bounded_head(repr(head), MAX_PATH_CHARS + 3)
        return ' '.join(part for part in (label, 'coverprofile', path) if part)
    return ' '.join(part for part in (label, 'in-memory coverprofile') if part)


def checked_file_name(name):
    """A non-blank profile file name that fits one record and cannot hide a line break.

    Go writes the name unescaped and `golang.org/x/tools/cover` `profile.go`
    (`parseLine`) splits the numeric suffix from the right, so an ordinary
    space, colon or backslash inside a name is literal. Only C0, DEL, C1,
    U+2028 and U+2029 are refused, the last two being ordinary name
    characters to Go's line scanner; a name UTF-8 cannot hold is refused too.
    """
    if not isinstance(name, str):
        raise ValueError('Coverprofile file name must be a string: ' + described(name))
    if not name or any(ord(ch) < 0x20 or 0x7f <= ord(ch) <= 0x9f or ch in '\u2028\u2029'
                       for ch in name):
        raise ValueError('Coverprofile file name is blank or holds a line separator '
                         'or control character')
    # Characters are counted first: a longer name can never fit, and encoding copies it whole.
    if len(name) > MAX_NAME_BYTES or len(name.encode('utf-8')) > MAX_NAME_BYTES:
        raise ValueError('Coverprofile file name is longer than a record can hold: '
                         + str(len(name)) + ' characters')
    return name


def decimal(text, label, minimum=1):
    """One digit group of the record as a canonical uint32 of at least `minimum`.

    Go's reader (`golang.org/x/tools/cover` `profile.go`, `seekBack`) also takes
    a sign and leading zeros; canonical ASCII decimal without them is deliberate.
    """
    if len(text) > 10 or (text[0] == '0' and len(text) > 1):
        raise ValueError(label + ' is not a canonical uint32: ' + text)
    value = int(text)
    if not minimum <= value <= UINT32_MAX:
        raise ValueError(label + ' must be from ' + str(minimum) + ' to '
                         + str(UINT32_MAX) + ': ' + text)
    return value


def checked_block(file, start_line, start_col, end_line, end_col, num_stmt):
    """(Block key, statement count) once the coordinates are proven valid.

    `cmd/cover` `addCounters` gives an empty body a counter with zero
    statements, so `num_stmt` may be a canonical 0 while the coordinates stay positive.
    """
    checked_file_name(file)
    coordinates = (start_line, start_col, end_line, end_col)
    if any(type(value) is not int or not 1 <= value <= UINT32_MAX for value in coordinates):
        raise ValueError('Block coordinates must be positive uint32: ('
                         + ', '.join(described(value) for value in coordinates) + ')')
    if type(num_stmt) is not int or not 0 <= num_stmt <= UINT32_MAX:
        raise ValueError('Block statement count must be a uint32: ' + described(num_stmt))
    if (start_line, start_col) > (end_line, end_col):
        raise ValueError('Block ends before it starts: ' + repr(coordinates))
    return (file, start_line, start_col, end_line, end_col), num_stmt


def parse_block_line(line):
    """(Block key, statement count, hit) of one `file:l.c,l.c stmts count` record."""
    match = BLOCK_RECORD.fullmatch(line)
    if not match:
        raise ValueError('Malformed coverprofile block: ' + repr(line))
    file, *numbers = match.groups()
    if numbers[5] not in ('0', '1'):
        raise ValueError('set-mode block count must be 0 or 1: ' + repr(line))
    coordinates = [decimal(number, 'Block coordinate') for number in numbers[:4]]
    num_stmt = decimal(numbers[4], 'Block statement count', minimum=0)
    key, num_stmt = checked_block(file, *coordinates, num_stmt)
    return key, num_stmt, int(numbers[5])


def coverprofile_blocks(lines):
    """Block index of decoded profile lines: the `mode: set` header, then unique records."""
    if next(lines, '') != MODE_HEADER + SUPPORTED_COVER_MODES[0]:
        raise ValueError('Coverprofile must start with a strict "mode: set" header')
    blocks = {}
    for line in lines:
        key, num_stmt, hit = parse_block_line(line)
        if key in blocks:
            raise ValueError('Duplicate coverprofile block: ' + repr(key))
        blocks[key] = (num_stmt, hit)
    return blocks


def parse_coverprofile(profile, max_bytes=MAX_PROFILE_BYTES, max_lines=MAX_PROFILE_LINES,
                       max_line_bytes=MAX_LINE_BYTES, label=None):
    """{block key: (statement count, hit)} of one strict set-mode coverprofile.

    `profile` is raw bytes or a file path; `label` (such as `seed`) prefixes a
    content error so a caller holding two profiles can tell them apart. The
    bounds are validated first, then size, line count and line length are
    checked before the matching allocation. An empty stream lacks the header;
    a header alone gives `{}`. Any other header than `mode: set`, a duplicate
    block or a malformed record raises ValueError naming the profile, as does
    every malformed argument. An unreadable path raises OSError with the path.
    """
    try:
        max_bytes, max_lines, max_line_bytes = checked_bounds(max_bytes, max_lines, max_line_bytes)
        data = coverprofile_bytes(profile, max_bytes)
        return coverprofile_blocks(coverprofile_lines(data, max_lines, max_line_bytes))
    except OSError as error:
        # A read() fault after a successful open carries no file name.
        if error.filename is None and isinstance(profile, (str, os.PathLike)):
            error.filename = os.fspath(profile)
        raise
    except ValueError as error:
        raise ValueError(profile_name(profile, label) + ': ' + str(error)) from error


def checked_provenance_shape(provenance):
    """Refuse all but a dict holding exactly the five binding fields.

    The fields are looked up one by one: the keys of a malformed mapping are
    never listed or copied, however many it holds.
    """
    if not isinstance(provenance, dict) or len(provenance) != len(PROVENANCE_FIELDS) or any(
            field not in provenance for field in PROVENANCE_FIELDS):
        raise ValueError('Provenance must define exactly ' + ', '.join(PROVENANCE_FIELDS))


def checked_provenance_values(provenance):
    """Refuse a field that is not a non-blank string, a digest that is not 64 lowercase
    hex digits or a cover mode that is not supported.

    A value is inspected, never trimmed: whatever its size, no copy of it is made. A
    padded digest or mode is therefore an unsupported one, not an accepted one.
    """
    for field in PROVENANCE_FIELDS:
        value = provenance[field]
        if not isinstance(value, str) or not value or value.isspace():
            raise ValueError('Provenance field must be a non-blank string: ' + field)
    if not re.fullmatch('[0-9a-f]{64}', provenance['source_sha256']):
        raise ValueError('Provenance source_sha256 must be 64 lowercase hex digits')
    if provenance['cover_mode'] not in SUPPORTED_COVER_MODES:
        # A rejected mode is a string of any size: only a bounded head of it reaches the message.
        raise ValueError('Unsupported cover mode: ' + bounded_head(provenance['cover_mode'], 64))


def verified_provenance(provenance):
    """Copy of a complete five-field binding; any other shape is an error."""
    checked_provenance_shape(provenance)
    checked_provenance_values(provenance)
    return dict(provenance)


def checked_inventory_block(block):
    """(Block key, statement count) of one inventory entry: the five block fields and num_stmt."""
    fields = BLOCK_FIELDS + ('num_stmt',)
    if not isinstance(block, (tuple, list)) or len(block) != len(fields):
        # The entry is not rendered: an oversized name must not be copied into a message.
        raise ValueError('Expected block must hold ' + ', '.join(fields))
    return checked_block(*block)


def expected_block_index(expected_blocks):
    """{block key: statement count} of the trusted inventory, which cannot be empty.

    `trusted` describes provenance, not size, so the inventory is refused as
    soon as it could not fit a profile under the hard bounds: no more than
    `MAX_PROFILE_LINES - 1` blocks and names one record line can hold.
    """
    try:
        blocks = iter(expected_blocks)
    except TypeError as error:
        raise ValueError('Expected block inventory must be a sequence of blocks') from error
    inventory = {}
    for block in blocks:
        if len(inventory) >= MAX_PROFILE_LINES - 1:
            raise ValueError('Expected block inventory exceeds the '
                             + str(MAX_PROFILE_LINES - 1) + ' block bound')
        key, num_stmt = checked_inventory_block(block)
        if key in inventory:
            raise ValueError('Duplicate block in the expected inventory: ' + repr(key))
        inventory[key] = num_stmt
    if not inventory:
        raise ValueError('Expected block inventory is empty: no block evidence to union')
    return inventory


def mismatch_sample(keys):
    """The smallest few mismatching keys and how many more there are, never the whole set."""
    sample = heapq.nsmallest(MISMATCH_SAMPLE, keys)
    if len(sample) < len(keys):
        return repr(sample) + ' and ' + str(len(keys) - len(sample)) + ' more'
    return repr(sample)


def checked_profile_hits(profile, inventory, kind):
    """{block key: 0|1} of one profile proven equal to the inventory."""
    blocks = parse_coverprofile(profile, label=kind)
    if not blocks:
        raise ValueError(profile_name(profile, kind) + ' is empty')
    missing = inventory.keys() - blocks.keys()
    unexpected = blocks.keys() - inventory.keys()
    if missing:
        raise ValueError(profile_name(profile, kind) + ' omits expected blocks: '
                         + mismatch_sample(missing))
    if unexpected:
        raise ValueError(profile_name(profile, kind) + ' has unexpected blocks: '
                         + mismatch_sample(unexpected))
    if any(num_stmt != inventory[key] for key, (num_stmt, _) in blocks.items()):
        raise ValueError(profile_name(profile, kind)
                         + ' statement count differs from the inventory')
    return {key: hit for key, (_, hit) in blocks.items()}


def bound_profile_hits(profile_entry, binding, inventory, kind):
    """Hits of one profile whose recorded provenance equals the verified binding."""
    if not isinstance(profile_entry, dict) or profile_entry.get('provenance') != binding:
        raise ValueError(kind + ' coverprofile provenance does not match the verified binding')
    return checked_profile_hits(profile_entry.get('profile'), inventory, kind)


def union_rows(inventory, hits):
    """Rows in deterministic block order, each keeping the hits of both kinds."""
    rows = []
    for key, num_stmt in sorted(inventory.items()):
        row = dict(zip(BLOCK_FIELDS, key), num_stmt=num_stmt)
        row.update((kind, hits[kind][key]) for kind in hits)
        rows.append(row)
    return rows


def weighted_ratio(covered, total):
    """Exact covered/total, or None when the inventory has no statement to weigh."""
    return Fraction(covered, total) if total else None


def union_report(provenance, rows):
    """Integer counts with exact ratios; the kinds stay separate and are never summed.

    A zero-statement block counts toward the block ratio only. When no block
    holds a statement the statement ratio is None instead of a division by zero.
    """
    uncovered = [row for row in rows if not (row['unit'] or row['seed'])]
    lost = sum(row['num_stmt'] for row in uncovered)
    statements = sum(row['num_stmt'] for row in rows)
    return {
        'provenance': provenance,
        'blocks': rows,
        'uncovered_blocks': uncovered,
        'total_blocks': len(rows),
        'covered_blocks': len(rows) - len(uncovered),
        'unit_covered_blocks': sum(row['unit'] for row in rows),
        'seed_covered_blocks': sum(row['seed'] for row in rows),
        'total_statements': statements,
        'covered_statements': statements - lost,
        'block_coverage': Fraction(len(rows) - len(uncovered), len(rows)),
        'statement_coverage': weighted_ratio(statements - lost, statements),
    }


def union_block_hits(unit, seed, expected_blocks, provenance):
    """Exact per-block union of a unit and a fuzz-seed set-mode coverprofile.

    `unit` and `seed` are dicts whose two keys are `provenance`, the
    binding recorded with that profile, and `profile`, its bytes or path.
    Each must equal the trusted `provenance` binding of one package and build;
    profiles of different builds are never unioned. `expected_blocks` is the
    complete (file, start_line, start_col, end_line, end_col, num_stmt)
    inventory derived from that bound source, and every profile must carry
    exactly those blocks. The report keeps the unit and seed hits apart; its
    ratios are exact Fractions of the counts, and a profile whose blocks are
    all unhit is a valid report with zero coverage.
    Every malformed argument raises ValueError; a profile path that cannot
    be read raises OSError.
    """
    binding = verified_provenance(provenance)
    inventory = expected_block_index(expected_blocks)
    hits = {kind: bound_profile_hits(entry, binding, inventory, kind)
            for kind, entry in (('unit', unit), ('seed', seed))}
    return union_report(binding, union_rows(inventory, hits))
