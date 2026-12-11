# SPDX-License-Identifier: Apache-2.0
"""Test-target binding cache regression and performance controls.

bind_target previously resolved every binding from scratch. A changed
helper rebinds each of its caller tests, and a caller may be a changed
target of its own, so one unit was walked many times per selection. The
verdict and rows of a unit are now resolved once per selection
(target_binding). The controls pin five facts: selections identical to a
verbatim reference of the former code path for every verdict, one
resolution per unit and side sequence (a new snapshot resolves again),
rows handed out fresh on every call, a memo that ends with the selection
pass, and bounded repeated-binding cost on a large caller fixture.
"""
import sys
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'go_policy'))
import critical_conservative as cc


def unit(name, refs=(), recv='', kind='', symbols=(), selrefs=()):
    return {'name': name, 'recv': recv, 'start': 1, 'end': 3,
            'hash': 'h-' + (name or 'anon') + '-' + recv,
            'refs': list(refs), 'floor_refs': [], 'selrefs': list(selrefs),
            'symbols': list(symbols), 'kind': kind}


PRODUCTION = 'pkg/auth/auth.go'
TESTS = 'pkg/auth/auth_test.go'
# Package-level production functions; Dispatch references a function by
# name in selector position (unresolved dispatch).
FUNCTIONS = [
    unit('Allowed', ['Limit']),
    unit('Guarded', ['Allowed']),
    unit('Check', ['Allowed'], recv='Handler'),
    unit('Dispatch', [], selrefs=['Allowed']),
]
# Every verdict: a direct caller, a helper caller, indirect dispatch, an
# unresolved-dispatch caller, a caller no production function consumes,
# a package-state caller and the caller of a var initializer.
CALLERS = [
    unit('helperFunc', ['Guarded']),
    unit('TestPlain', ['Allowed']),
    unit('TestViaHelper', ['helperFunc']),
    unit('TestIndirect', ['Handler.Check'], selrefs=['Check']),
    unit('TestUnresolved', ['Dispatch']),
    unit('TestNoConsumer', ['Sprintf']),
    unit('TestState', ['counter']),
    unit('TestViaVar', ['check']),
]
# The current tree rebound the initializer; the base tree bound Allowed.
STATE_VARS = {'counter', 'mu'}


def side_with(initializer):
    return cc.Side([{'path': PRODUCTION, 'units': list(FUNCTIONS)},
                    {'path': TESTS, 'units': CALLERS + [
                        unit('', [initializer], kind='var', symbols=['check'])]}],
                   Path('.'))


def callers(side):
    return {row['name']: row for row in side.test_units() if row['name']}


def reference_bind(unit_row, reason, current, state_vars, selection,
                   previous=None, obligate=False):
    """Verbatim former bind_target: resolve on every call."""
    refs, floors, selrefs = cc.target_closure(unit_row, current)
    if previous is not None:
        other_refs, other_floors, other_selrefs = cc.declaration_refs(refs, previous)
        refs |= other_refs
        floors |= other_floors
        selrefs |= other_selrefs
    sides = [current] if previous is None else [current, previous]
    effect, unresolved, raw = cc.production_closure(
        cc.resolve_production(refs, floors, sides), sides)
    spellings = {cc.parse_key(ref)[1] for ref in refs | effect | raw}
    if state_vars & spellings:
        selection.widen(reason + ' references global state')
        return
    names = {row['name'] for row in current.functions()}
    if selrefs & names:
        selection.widen(reason + ' references indirect dispatch')
        dynamic = cc.resolve_production(selrefs & names, selrefs & names, sides)
        obligated = cc.current_consumers(effect | dynamic, current)
        if obligated:
            selection.note_lost_baseline(unit_row['name'], obligated)
        return
    if unresolved:
        selection.widen(reason + ' reaches unresolved production dispatch')
    consumers = cc.current_consumers(effect, current)
    if not consumers:
        selection.widen(reason + ' has no bindable production consumer')
        return
    for row in consumers:
        selection.add(row, reason)
    if obligate:
        selection.note_lost_baseline(unit_row['name'], consumers)


def selected_names(selection):
    return sorted(cc.identity_key(row) for row in selection.rows.values())


def selection_state(selection):
    """Everything a selection retains, in the order it was retained."""
    return (selected_names(selection),
            [(label, list(notes)) for label, notes in selection.reasons.items()],
            list(selection.widenings),
            [(name, [cc.unit_key(row) for row in rows])
             for name, rows in selection.lost_baseline],
            sorted(selection.seed_rows))


def bind_sequence(bind, current, previous):
    """The calls one selection makes: changed targets, then helper callers."""
    selection = cc.Selection('pkg/auth')
    rows = callers(current)
    for name, row in rows.items():
        if name.startswith('Test'):
            bind(row, 'changed test target: ' + name, current, STATE_VARS,
                 selection, previous, obligate=True)
    for name, row in rows.items():
        if name.startswith('Test'):
            bind(row, 'test helper changed: helperFunc → ' + name, current,
                 STATE_VARS, selection, previous)
    # helperFunc itself is a changed helper, not a test target: a plain
    # binding with no previous side.
    bind(rows['helperFunc'], 'changed helper: helperFunc', current,
         STATE_VARS, selection)
    return selection


class TargetBindingCacheTests(unittest.TestCase):
    def setUp(self):
        cc.reset_selection()
        self.addCleanup(cc.reset_selection)
        self.current = side_with('Limit')
        self.previous = side_with('Allowed')

    def test_every_verdict_matches_the_reference(self):
        """One reference call per caller and side shape keeps the expected
        verdict and rows explicit."""
        expected = {
            'TestPlain': ('resolved', ('Allowed',)),
            'TestViaHelper': ('resolved', ('Allowed', 'Guarded')),
            'TestIndirect': ('indirect dispatch', ('Allowed', 'Handler.Check')),
            'TestUnresolved': ('unresolved', ('Dispatch',)),
            'TestNoConsumer': ('resolved', ()),
            'TestState': ('global state', ()),
            'TestViaVar': ('resolved', ('Allowed',)),
        }
        rows = callers(self.current)
        for name, (verdict, wanted) in expected.items():
            with self.subTest(caller=name):
                got_verdict, got_rows = cc.target_binding(
                    rows[name], self.current, self.previous, STATE_VARS)
                self.assertEqual(got_verdict, verdict)
                self.assertEqual([cc.identity_key(row) for row in got_rows],
                                 list(wanted))
        # Without the base side the rebinding initializer reaches nothing.
        verdict, bare_rows = cc.target_binding(rows['TestViaVar'], self.current,
                                               None, STATE_VARS)
        self.assertEqual((verdict, bare_rows), ('resolved', []))

    def test_selection_matches_the_reference_for_every_verdict(self):
        """Cached bindings select exactly what per-call resolution selected."""
        reference = bind_sequence(reference_bind, self.current, self.previous)
        cached = bind_sequence(cc.bind_target, self.current, self.previous)
        self.assertEqual(selection_state(cached), selection_state(reference))
        # Indirect dispatch widens and queues its bodies instead of
        # selecting them: Handler.Check is an obligation, not a row.
        self.assertEqual(selected_names(cached), ['Allowed', 'Dispatch', 'Guarded'])
        self.assertEqual(
            sorted(name for name, _rows in cached.lost_baseline),
            ['TestIndirect', 'TestPlain', 'TestUnresolved', 'TestViaHelper',
             'TestViaVar'])
        # A selection bound without a base side agrees as well.
        bare = bind_sequence(cc.bind_target, self.current, None)
        self.assertEqual(selection_state(bare),
                         selection_state(bind_sequence(reference_bind,
                                                       self.current, None)))
        self.assertEqual(selected_names(bare), ['Allowed', 'Dispatch', 'Guarded'])
        self.assertNotIn('TestViaVar', [name for name, _rows in bare.lost_baseline])

    def test_unit_resolves_once_per_side_sequence(self):
        row = callers(self.current)['TestViaHelper']
        with mock.patch.object(cc, 'resolve_target_binding',
                               wraps=cc.resolve_target_binding) as resolves:
            selection = cc.Selection('pkg/auth')
            for index in range(5):
                cc.bind_target(row, 'reason %d' % index, self.current,
                               STATE_VARS, selection, self.previous,
                               obligate=index % 2 == 0)
            self.assertEqual(resolves.call_count, 1, resolves.call_count)
            # Another side sequence is another binding.
            cc.bind_target(row, 'no base side', self.current, STATE_VARS,
                           selection)
            self.assertEqual(resolves.call_count, 2, resolves.call_count)
            # A distinct snapshot of equal content resolves independently.
            other = side_with('Limit')
            cc.bind_target(callers(other)['TestViaHelper'], 'new snapshot',
                           other, STATE_VARS, selection)
            self.assertEqual(resolves.call_count, 3, resolves.call_count)

    def test_reasons_and_obligations_stay_with_each_call(self):
        row = callers(self.current)['TestPlain']
        selection = cc.Selection('pkg/auth')
        cc.bind_target(row, 'first reason', self.current, STATE_VARS, selection)
        cc.bind_target(row, 'second reason', self.current, STATE_VARS,
                       selection, self.previous, obligate=True)
        self.assertEqual(selection.reasons['Allowed'],
                         ['first reason', 'second reason'])
        self.assertEqual([name for name, _rows in selection.lost_baseline],
                         ['TestPlain'])

    def test_rows_return_fresh_on_every_call(self):
        row = callers(self.current)['TestPlain']
        first = cc.target_binding(row, self.current, self.previous, STATE_VARS)[1]
        second = cc.target_binding(row, self.current, self.previous, STATE_VARS)[1]
        self.assertEqual(first, second)
        self.assertIsNot(first, second)
        first.append(unit('Extra'))
        del second[0]
        again = cc.target_binding(row, self.current, self.previous, STATE_VARS)
        self.assertEqual([cc.identity_key(item) for item in again[1]], ['Allowed'])

    def test_reset_selection_ends_the_memo(self):
        row = callers(self.current)['TestPlain']
        with mock.patch.object(cc, 'resolve_target_binding',
                               wraps=cc.resolve_target_binding) as resolves:
            selection = cc.Selection('pkg/auth')
            cc.bind_target(row, 'one pass', self.current, STATE_VARS, selection)
            cc.reset_selection()
            self.assertEqual(len(cc.TARGET_BINDINGS), 0)
            cc.bind_target(row, 'next pass', self.current, STATE_VARS, selection)
            self.assertEqual(resolves.call_count, 2, resolves.call_count)

    def test_many_bindings_stay_bounded(self):
        """One changed helper, 400 callers, each bound as a changed target
        and as the helper's caller: 800 bindings, 400 resolutions."""
        tests = [unit('helperFunc', ['Guarded'])]
        tests += [unit('Test%03d' % index, ['helperFunc']) for index in range(400)]
        side = cc.Side([{'path': PRODUCTION, 'units': list(FUNCTIONS)},
                        {'path': TESTS, 'units': tests}], Path('.'))
        selection = cc.Selection('pkg/auth')
        with mock.patch.object(cc, 'resolve_target_binding',
                               wraps=cc.resolve_target_binding) as resolves:
            started = time.monotonic()
            for row in side.test_units():
                if row['name'].startswith('Test'):
                    cc.bind_target(row, 'changed test target: ' + row['name'],
                                   side, STATE_VARS, selection, obligate=True)
                    cc.bind_target(row, 'test helper changed: helperFunc → '
                                   + row['name'], side, STATE_VARS, selection)
            elapsed = time.monotonic() - started
            self.assertEqual(resolves.call_count, 400, resolves.call_count)
        self.assertEqual(selected_names(selection), ['Allowed', 'Guarded'])
        self.assertEqual(len(selection.lost_baseline), 400)
        self.assertLess(elapsed, 5.0, 'cached bindings took %.2fs' % elapsed)


if __name__ == '__main__':
    unittest.main()
