# SPDX-License-Identifier: Apache-2.0
"""Every test module under scripts/quality/tests must hand its tests to unittest.

Declare test* methods directly on module-level, statically resolved TestCase
classes. Conditional writes invalidate base aliases. Async methods require
IsolatedAsyncioTestCase. Every module must yield a local case, and every
declared method must survive load_tests on its declaring class. Decorators
must preserve the method's source identity (e.g. via functools.wraps).
Collection, including standard skips, is distinct from successful execution.
"""
import ast
import importlib
import inspect
from pathlib import Path
import sys
import tempfile
import types
import unittest
from unittest import mock

TESTS_DIR = Path(__file__).resolve().parent
TEST_PREFIX = unittest.TestLoader.testMethodPrefix
ASYNC_CAPABLE = {'unittest.TestCase': False, 'unittest.case.TestCase': False,
                 'unittest.IsolatedAsyncioTestCase': True,
                 'unittest.async_case.IsolatedAsyncioTestCase': True}
FUNCTIONS = (ast.FunctionDef, ast.AsyncFunctionDef)

# (source, expected finding): shapes the unittest loader cannot collect.
HIDDEN = (
    ('def test_orphan():\n    pass\n',
     'line 1: test_orphan sits at module level'),
    ('if __name__ == "__main__":\n    def test_hidden():\n        pass\n',
     'line 2: test_hidden sits inside an if statement'),
    ('def run():\n    def test_inner():\n        pass\n',
     'line 2: test_inner sits inside function run'),
    ('class Harness:\n    def test_member(self):\n        pass\n',
     'line 2: test_member sits in non-TestCase class Harness'),
    ('import unittest\n\n\n@unittest.skip("later")\n'
     'def test_skipped_orphan():\n    pass\n',
     'line 5: test_skipped_orphan sits at module level'),
    ('async def test_async_orphan():\n    pass\n',
     'line 1: test_async_orphan sits at module level'),
)
# (source, collected cases); the subclass in the second source also
# inherits its base's test.
DISCOVERED = (
    ('import unittest\n\n\nclass T(unittest.TestCase):\n'
     '    def test_ok(self):\n        pass\n', 1),
    ('import unittest\n\n\n'
     'class Base(unittest.TestCase):\n    def test_inherited(self):\n        pass\n'
     '\n\nclass T(Base):\n    def test_own(self):\n        pass\n', 3),
    ('from unittest import TestCase\n\n\nclass T(TestCase):\n'
     '    def test_ok(self):\n        pass\n', 1),
    ('from unittest import TestCase as Base\nclass T(Base):\n'
     '    def test_ok(self): pass\n', 1),
    ('import unittest as ut\nclass T(ut.TestCase):\n'
     '    def test_ok(self): pass\n', 1),
    ('from unittest.case import TestCase as T\nclass Base(T): pass\n'
     'class Child(Base):\n    def test_ok(self): pass\n', 1),
)
HELPERS_ONLY = 'def collected_ids(suite):\n    return []\n'
LIVE = ('import unittest\nclass Live(unittest.TestCase):\n'
        '    def test_live(self): pass\n')


def gate_modules(tests_dir):
    """The test_*.py files the self gate loads from a directory, in its order."""
    return sorted(path for path in tests_dir.glob('test_*.py')
                  if path.is_file())


def resolve_base(expr, bindings):
    if isinstance(expr, ast.Name):
        return bindings.get(expr.id)
    if isinstance(expr, ast.Attribute):
        owner = resolve_base(expr.value, bindings)
        if isinstance(owner, str):
            return f'{owner}.{expr.attr}'
    return None


def bind_import(node, bindings):
    for alias in node.names:
        if alias.name == '*':
            bindings.clear()
        elif isinstance(node, ast.ImportFrom):
            module = '.' * node.level + (node.module or '')
            bindings[alias.asname or alias.name] = f'{module}.{alias.name}'
        else:
            root = alias.name.split('.')[0]
            bindings[alias.asname or root] = alias.name if alias.asname else root


def bind_target(target, value, bindings):
    if isinstance(target, ast.Name):
        bindings[target.id] = value
    elif isinstance(target, (ast.List, ast.Tuple)):
        for item in target.elts:
            bind_target(item, None, bindings)
    elif isinstance(target, ast.Starred):
        bind_target(target.value, None, bindings)


def possible_writes(node):
    """Names a compound statement may write, without entering nested scopes."""
    match node:
        case ast.ClassDef() | ast.FunctionDef() | ast.AsyncFunctionDef():
            yield node.name
            return
        case ast.Import() | ast.ImportFrom():
            for alias in node.names:
                yield alias.asname or alias.name.split('.')[0]
        case ast.Name(ctx=ast.Store() | ast.Del()):
            yield node.id
        case ast.ExceptHandler() | ast.MatchAs() | ast.MatchStar():
            yield node.name
        case ast.MatchMapping():
            yield node.rest
    for child in ast.iter_child_nodes(node):
        yield from possible_writes(child)


def update_bindings(node, bindings):
    match node:
        case ast.Import() | ast.ImportFrom():
            bind_import(node, bindings)
        case ast.Assign():
            value = resolve_base(node.value, bindings)
            for target in node.targets:
                bind_target(target, value, bindings)
        case ast.AnnAssign() if node.value is not None:
            bind_target(node.target, resolve_base(node.value, bindings), bindings)
        case _:
            for name in possible_writes(node):
                if name == '*':
                    bindings.clear()
                bindings.pop(name, None)


def case_class_nodes(tree):
    """Resolve direct module classes against bindings at definition time."""
    bindings = {}
    cases = {}
    for node in tree.body:
        if not isinstance(node, ast.ClassDef):
            update_bindings(node, bindings)
            continue
        bases = {resolve_base(base, bindings) for base in node.bases}
        kinds = [ASYNC_CAPABLE[base] for base in bases if base in ASYNC_CAPABLE]
        if kinds:
            cases[node] = any(kinds)
            bindings[node.name] = ('unittest.IsolatedAsyncioTestCase' if cases[node]
                                   else 'unittest.TestCase')
        else:
            bindings.pop(node.name, None)
    return cases


def enclosing(parent):
    """Where a function is defined, for the finding text."""
    if isinstance(parent, ast.ClassDef):
        return 'in non-TestCase class ' + parent.name
    if isinstance(parent, (ast.FunctionDef, ast.AsyncFunctionDef)):
        return 'inside function ' + parent.name
    if isinstance(parent, ast.If):
        return 'inside an if statement'
    if isinstance(parent, ast.Module):
        return 'at module level'
    return 'inside a ' + type(parent).__name__ + ' statement'


def hidden_tests(source, filename='<source>'):
    """Report unsupported test locations or runners before importing a module."""
    tree = ast.parse(source, filename=filename)
    parents = {child: node for node in ast.walk(tree)
               for child in ast.iter_child_nodes(node)}
    cases = case_class_nodes(tree)
    findings = []
    for node in ast.walk(tree):
        if not (isinstance(node, FUNCTIONS)
                and node.name.startswith(TEST_PREFIX)):
            continue
        parent = parents[node]
        if parent not in cases:
            findings.append('line %d: %s sits %s'
                            % (node.lineno, node.name, enclosing(parent)))
        elif isinstance(node, ast.AsyncFunctionDef) and not cases[parent]:
            findings.append(f'line {node.lineno}: {parent.name}.{node.name} '
                            'requires IsolatedAsyncioTestCase')
    return findings


def hidden_tests_in(tests_dir):
    """Findings of each test module in a directory that has any."""
    findings = {}
    for path in gate_modules(tests_dir):
        labels = hidden_tests(path.read_bytes(), str(path))
        if labels:
            findings[path.name] = labels
    return findings


def suite_cases(test):
    if isinstance(test, unittest.loader._FailedTest):
        raise ValueError(f'failed to load {test.id()}')
    if isinstance(test, unittest.suite.BaseTestSuite):
        for item in test:
            yield from suite_cases(item)
    elif isinstance(test, unittest.TestCase):
        yield test
    else:
        raise ValueError(f'not a unittest case: {test!r}')


def loaded_cases(module):
    loader = unittest.TestLoader()
    suite = loader.loadTestsFromModule(module)
    if loader.errors:
        raise ValueError('\n'.join(loader.errors))
    return list(suite_cases(suite))


def declared_methods(tree):
    for cls in tree.body:
        if not isinstance(cls, ast.ClassDef):
            continue
        for method in cls.body:
            if isinstance(method, FUNCTIONS) and method.name.startswith(TEST_PREFIX):
                start = min([method.lineno] + [d.lineno for d in method.decorator_list])
                yield (f'{cls.name}.{method.name}', start), method


def check_async_runner(case, bound, code):
    if code.co_flags & inspect.CO_ASYNC_GENERATOR:
        raise ValueError(f'{code.co_qualname} is an async generator, not a coroutine')
    if not code.co_flags & inspect.CO_COROUTINE:
        return
    skipped = getattr(bound, '__unittest_skip__', False)
    if not isinstance(case, unittest.IsolatedAsyncioTestCase) or not (skipped or inspect.iscoroutinefunction(bound)):
        raise ValueError(f'{code.co_qualname} requires an awaited coroutine method')


def collected_method(case, module, filename):
    cls = type(case)
    if vars(module).get(cls.__name__) is not cls:
        return None
    name = case._testMethodName
    bound = getattr(case, name)
    code = getattr(inspect.unwrap(bound), '__code__', None)
    if code is None or code.co_filename != filename:
        return None
    if code.co_qualname != f'{cls.__name__}.{name}':
        return None
    check_async_runner(case, bound, code)
    return code.co_qualname, code.co_firstlineno


def checked_case_count(path, module):
    filename = str(path.resolve())
    local = [case for case in loaded_cases(module) if type(case).__module__ == module.__name__]
    collected = {collected_method(case, module, filename) for case in local}
    missing = [f'{path.name}:{method.lineno}: {key[0]} not collected'
               for key, method in declared_methods(ast.parse(path.read_bytes(), filename))
               if key not in collected]
    if missing:
        raise ValueError('\n'.join(missing))
    return len(local)


def case_counts(tests_dir):
    """Discovered test cases per test module of a directory.

    Modules are imported by bare name with the directory first on
    sys.path, the import scope the self gate uses, and stay out of
    sys.modules unless they were already loaded. An import failure raises
    instead of letting the loader's placeholder error case count as a test.
    """
    counts = {}
    with (mock.patch.object(sys, 'path', [str(tests_dir)] + sys.path),
          mock.patch.dict(sys.modules)):
        for path in gate_modules(tests_dir):
            counts[path.stem] = checked_case_count(path, importlib.import_module(path.stem))
    return counts


def modules_without_tests(counts):
    """Modules whose discovered test-case count is below one."""
    return sorted(stem for stem, count in counts.items() if count < 1)


def module_from_source(source, name):
    """Module built from in-memory source; never imported or cached."""
    module = types.ModuleType(name)
    exec(compile(source, '<%s>' % name, 'exec'), module.__dict__)
    return module


class SourceViewControls(unittest.TestCase):
    """In-memory sources against the source view."""

    def test_every_uncollectable_shape_is_reported(self):
        for source, expected in HIDDEN:
            with self.subTest(expected=expected):
                self.assertEqual(hidden_tests(source), [expected])

    def test_collected_shapes_and_plain_helpers_are_not_reported(self):
        for source, _cases in DISCOVERED:
            with self.subTest(source=source):
                self.assertEqual(hidden_tests(source), [])
        self.assertEqual(hidden_tests(HELPERS_ONLY), [])

    def test_conditional_test_method_is_reported(self):
        # Collected only while its condition holds; skipUnless is the form
        # that keeps such a test visible.
        source = ('import unittest\n\n\nclass T(unittest.TestCase):\n'
                  '    if HAVE_TOOL:\n        def test_conditional(self):\n'
                  '            pass\n')
        self.assertEqual(hidden_tests(source),
                         ['line 6: test_conditional sits inside an if statement'])

    def assert_mixed_module(self, suffix, finding):
        source = LIVE + suffix
        self.assertEqual(len(loaded_cases(module_from_source(source, 'control'))), 1)
        self.assertEqual(hidden_tests(source), [finding])

    def test_nested_plain_class_shares_live_class_name(self):
        self.assert_mixed_module('class Container:\n    class Live:\n'
                                 '        def test_lost(self): pass\n',
                                 'line 6: test_lost sits in non-TestCase class Live')

    def test_plain_base_named_testcase_is_not_unittest(self):
        self.assert_mixed_module('class TestCase: pass\nclass Plain(TestCase):\n'
                                 '    def test_lost(self): pass\n',
                                 'line 6: test_lost sits in non-TestCase class Plain')

    def test_later_subclass_uses_redefined_local_base(self):
        self.assert_mixed_module('class Base(unittest.TestCase): pass\n'
                                 'class Base: pass\nclass Plain(Base):\n'
                                 '    def test_lost(self): pass\n',
                                 'line 7: test_lost sits in non-TestCase class Plain')

    def test_reassignment_shadows_each_import_alias(self):
        for setup, base in (
            ('from unittest import TestCase as Base\nBase = object', 'Base'),
            ('from unittest.case import TestCase as T\nT = object', 'T'),
            ('import unittest as ut\nut = type("Fake", (), {"TestCase": object})',
             'ut.TestCase'),
        ):
            with self.subTest(base=base):
                self.assert_mixed_module(f'{setup}\nclass Plain({base}):\n'
                                         '    def test_lost(self): pass\n',
                                         'line 7: test_lost sits in non-TestCase class Plain')

    def test_conditional_bindings_are_not_trusted_after_the_statement(self):
        for statement, line in (
            ('if True:\n    Base = object', 8),
            ('if False: pass\nelse: Base = object', 8),
            ('try: pass\nfinally: Base = object', 8),
            ('from contextlib import nullcontext\nwith nullcontext(object) as Base: pass', 8),
            ('for Base in [object]: pass', 7),
            ('match object:\n    case Base: pass', 8),
            ('if True:\n    from builtins import object as Base', 8),
            ('while True:\n    class Base: pass\n    break', 9),
        ):
            with self.subTest(statement=statement):
                self.assert_mixed_module('from unittest import TestCase as Base\n'
                                         f'{statement}\nclass Plain(Base):\n'
                                         '    def test_lost(self): pass\n',
                                         f'line {line}: test_lost sits in non-TestCase class Plain')

    def test_untaken_deletion_still_invalidates_the_module_alias(self):
        source = LIVE + ('import unittest as ut\nif False: del ut\n'
                         'class Maybe(ut.TestCase):\n    def test_maybe(self): pass\n')
        self.assertEqual(len(loaded_cases(module_from_source(source, 'control'))), 2)
        self.assertEqual(hidden_tests(source), ['line 7: test_maybe sits in non-TestCase class Maybe'])

    def test_possible_exception_and_mapping_captures_invalidate_an_alias(self):
        for statement in ('try: pass\nexcept Exception as Base: pass',
                          'match None:\n    case {**Base}: pass',
                          'match None:\n    case [*Base]: pass',
                          'if False:\n    from builtins import *'):
            with self.subTest(statement=statement):
                source = LIVE + (f'from unittest import TestCase as Base\n{statement}\n'
                                 'class Maybe(Base):\n    def test_maybe(self): pass\n')
                self.assertEqual(len(loaded_cases(module_from_source(source, 'control'))), 2)
                self.assertEqual(hidden_tests(source),
                                 ['line 8: test_maybe sits in non-TestCase class Maybe'])

    def test_alias_can_be_restored_after_an_ambiguous_write(self):
        source = LIVE + ('from unittest import TestCase as Base\nif True: del Base\n'
                         'Base = unittest.TestCase\nclass Restored(Base):\n'
                         '    def test_back(self): pass\n')
        self.assertEqual(hidden_tests(source), [])
        self.assertEqual(len(loaded_cases(module_from_source(source, 'control'))), 2)

    def test_plain_case_does_not_await_a_collected_async_method(self):
        source = LIVE + ('class Extra(unittest.TestCase):\n'
                         '    async def test_body(self): self.fail("async body reached")\n')
        self.assertEqual(len(loaded_cases(module_from_source(source, 'control'))), 2)
        self.assertEqual(hidden_tests(source), ['line 5: Extra.test_body requires IsolatedAsyncioTestCase'])

    def test_async_case_alias_and_local_descendant_reach_the_async_assertion(self):
        source = LIVE + ('from unittest import IsolatedAsyncioTestCase as Async\n'
                         'class Base(Async): pass\nAlias = Base\nclass Extra(Alias):\n'
                         '    async def test_body(self): self.fail("async body reached")\n')
        self.assertEqual(hidden_tests(source), [])
        result = unittest.TestResult()
        unittest.TestLoader().loadTestsFromModule(module_from_source(source, 'control')).run(result)
        self.assertEqual(result.testsRun, 2)
        self.assertEqual(result.errors, [])
        self.assertEqual([case.id() for case, _ in result.failures], ['control.Extra.test_body'])
        self.assertIn('AssertionError: async body reached', result.failures[0][1])


class LoaderViewControls(unittest.TestCase):
    """In-memory modules against the loader view."""

    def test_none_of_the_uncollectable_shapes_yields_a_test_case(self):
        for source, _expected in HIDDEN:
            with self.subTest(source=source):
                module = module_from_source(source, 'control')
                self.assertEqual(loaded_cases(module), [])

    def test_collected_shapes_yield_their_hand_counted_cases(self):
        for source, cases in DISCOVERED:
            with self.subTest(source=source):
                module = module_from_source(source, 'control')
                self.assertEqual(len(loaded_cases(module)), cases)

    def test_module_without_any_test_case_is_named(self):
        counts = {'helpers_only': len(loaded_cases(
            module_from_source(HELPERS_ONLY, 'control')))}
        self.assertEqual(counts, {'helpers_only': 0})
        self.assertEqual(modules_without_tests(counts), ['helpers_only'])

    def test_broken_load_tests_is_an_error_not_a_case(self):
        module = module_from_source(LIVE + 'def load_tests(loader, suite, pattern):\n'
                                    '    raise RuntimeError("broken hook")\n', 'control')
        with self.assertRaisesRegex(ValueError, 'RuntimeError: broken hook'):
            loaded_cases(module)

    def test_hook_cannot_return_another_loaders_error_as_a_case(self):
        module = module_from_source(LIVE + 'def load_tests(loader, suite, pattern):\n'
                                    '    other = unittest.TestLoader()\n'
                                    '    suite.addTest(other.loadTestsFromName("unittest.missing_case"))\n'
                                    '    return suite\n', 'control')
        with self.assertRaisesRegex(ValueError, 'failed to load .*missing_case'):
            loaded_cases(module)


class DirectoryControls(unittest.TestCase):
    """Both views over a throwaway directory: one live module, two dead ones."""

    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix='unittest-discovery-guard-')
        self.addCleanup(temp.cleanup)
        self.tests_dir = Path(temp.name)
        (self.tests_dir / 'test_control_live.py').write_text(
            DISCOVERED[0][0], encoding='utf-8')
        (self.tests_dir / 'test_control_orphan.py').write_text(
            HIDDEN[0][0], encoding='utf-8')
        (self.tests_dir / 'test_control_main_guard.py').write_text(
            HIDDEN[1][0], encoding='utf-8')

    def test_source_view_names_the_dead_modules_only(self):
        self.assertEqual(hidden_tests_in(self.tests_dir), {
            'test_control_main_guard.py': [HIDDEN[1][1]],
            'test_control_orphan.py': [HIDDEN[0][1]],
        })

    def test_loader_view_counts_the_live_module_and_rejects_the_dead_ones(self):
        counts = case_counts(self.tests_dir)
        self.assertEqual(counts, {'test_control_live': 1,
                                  'test_control_orphan': 0,
                                  'test_control_main_guard': 0})
        self.assertEqual(modules_without_tests(counts),
                         ['test_control_main_guard', 'test_control_orphan'])


class MethodCoverageControls(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix='unittest-method-coverage-')
        self.addCleanup(temp.cleanup)
        self.path = Path(temp.name) / 'test_method_control.py'

    def assert_missing(self, source, expected):
        self.path.write_text(source, encoding='utf-8')
        with self.assertRaises(ValueError) as caught:
            case_counts(self.path.parent)
        self.assertEqual(str(caught.exception), 'test_method_control.py:' + expected)

    def test_replaced_class_is_reported_even_with_another_live_case(self):
        for replacement in ('class Extra(unittest.TestCase):\n    def test_body(self): pass',
                            'class Extra: pass', 'Extra = Live', 'del Extra'):
            with self.subTest(replacement=replacement):
                self.assert_missing(LIVE + 'class Extra(unittest.TestCase):\n'
                                    '    def test_body(self): self.fail("lost")\n' + replacement,
                                    '5: Extra.test_body not collected')

    def test_missing_method_is_reported_at_its_original_definition(self):
        for replacement in ('    def test_body(self): pass', '    test_body = None',
                            '    del test_body', 'Extra.test_body = None', 'del Extra.test_body',
                            'Extra.test_body = Live.test_live'):
            with self.subTest(replacement=replacement):
                self.assert_missing(LIVE + 'class Extra(unittest.TestCase):\n'
                                    '    def test_body(self): self.fail("lost")\n' + replacement,
                                    '5: Extra.test_body not collected')

    def test_decorator_that_drops_a_test_is_reported(self):
        self.assert_missing(LIVE + 'def drop(method): return None\nclass Extra(unittest.TestCase):\n'
                            '    @drop\n    def test_body(self): self.fail("lost")\n',
                            '7: Extra.test_body not collected')

    def test_hook_cannot_substitute_inherited_or_same_named_methods(self):
        self.assert_missing(LIVE + 'class Child(Live): pass\nclass Extra(unittest.TestCase):\n'
                            '    def test_live(self): pass\ndef load_tests(loader, suite, pattern):\n'
                            '    return unittest.TestSuite([Child("test_live"), Extra("test_live")])',
                            '3: Live.test_live not collected')

    def test_hook_returning_only_the_live_class_names_the_dropped_method(self):
        self.assert_missing(LIVE + 'class Extra(unittest.TestCase):\n'
                            '    def test_body(self): self.fail("lost")\n'
                            'def load_tests(loader, suite, pattern):\n'
                            '    return loader.loadTestsFromTestCase(Live)',
                            '5: Extra.test_body not collected')

    def test_sync_wrapper_cannot_return_an_unawaited_async_test(self):
        self.path.write_text(LIVE + 'from functools import wraps\ndef sync(fn):\n'
                             '    @wraps(fn)\n    def wrapped(self): return fn(self)\n'
                             '    return wrapped\nclass Extra(unittest.IsolatedAsyncioTestCase):\n'
                             '    @sync\n    async def test_async(self): self.fail("lost")\n')
        with self.assertRaises(ValueError) as caught:
            case_counts(self.path.parent)
        self.assertEqual(str(caught.exception), 'Extra.test_async requires an awaited coroutine method')

    def test_async_case_cannot_execute_an_async_generator_body(self):
        self.path.write_text(LIVE + 'class Extra(unittest.IsolatedAsyncioTestCase):\n'
                             '    async def test_async(self): self.fail("lost"); yield\n')
        with self.assertRaises(ValueError) as caught:
            case_counts(self.path.parent)
        self.assertEqual(str(caught.exception), 'Extra.test_async is an async generator, not a coroutine')

    def test_foreign_case_does_not_make_a_module_nonempty(self):
        self.path.write_text('from unittest import FunctionTestCase\n'
                             'def load_tests(loader, suite, pattern):\n'
                             '    return loader.suiteClass([FunctionTestCase(lambda: None)])\n')
        self.assertEqual(case_counts(self.path.parent), {'test_method_control': 0})

    def test_standard_decorators_and_async_case_survive_collection(self):
        self.path.write_text(LIVE + 'class Extra(unittest.IsolatedAsyncioTestCase):\n'
                             '    @unittest.skip("later")\n    def test_skip(self): pass\n'
                             '    @staticmethod\n    def test_static(): pass\n'
                             '    @classmethod\n    def test_class(cls): pass\n'
                             '    async def test_async(self): pass\n'
                             '    @unittest.skip("later")\n    async def test_skip_async(self): pass\n')
        self.assertEqual(case_counts(self.path.parent), {'test_method_control': 6})


class QualityTestTreeTests(unittest.TestCase):
    """The real modules under scripts/quality/tests."""

    def test_no_test_function_sits_outside_a_test_case_class(self):
        self.assertEqual(hidden_tests_in(TESTS_DIR), {})

    def test_every_test_module_yields_test_cases_to_the_loader(self):
        counts = case_counts(TESTS_DIR)
        self.assertIn('test_unittest_discovery_guard', counts)
        self.assertEqual(modules_without_tests(counts), [])


if __name__ == '__main__':
    unittest.main()
