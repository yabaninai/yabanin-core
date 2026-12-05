# SPDX-License-Identifier: Apache-2.0
"""Every test module under scripts/quality/tests must hand its tests to unittest.

The self gate loads these modules with
unittest.TestLoader().loadTestsFromNames, which collects only methods of
TestCase subclasses. A test written as a bare top-level function, nested
under an `if __name__ == "__main__":` guard or tucked into a helper is
never collected, so its module passes as an empty run. Two independent
views are pinned, each with positive and known-red controls: the source
(every `def test*` is a direct member of a TestCase subclass) and the
loader (every test_*.py module yields at least one test case).
"""
import ast
import importlib
from pathlib import Path
import sys
import tempfile
import types
import unittest
from unittest import mock

TESTS_DIR = Path(__file__).resolve().parent
TEST_PREFIX = unittest.TestLoader.testMethodPrefix
CASE_BASES = ('TestCase', 'IsolatedAsyncioTestCase')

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
)
HELPERS_ONLY = 'def collected_ids(suite):\n    return []\n'


def gate_modules(tests_dir):
    """The test_*.py files the self gate loads from a directory, in its order."""
    return sorted(path for path in tests_dir.glob('test_*.py')
                  if path.is_file())


def is_case_base(base):
    """Whether a base spelling names one of unittest's test case classes."""
    return base.rsplit('.', 1)[-1] in CASE_BASES


def case_class_names(tree):
    """Names of the module classes that derive from a test case base.

    A base class is bound before its subclass is defined, so one pass in
    definition order also resolves chains through local base classes.
    """
    cases = set()
    for node in tree.body:
        if not isinstance(node, ast.ClassDef):
            continue
        bases = [ast.unparse(base) for base in node.bases]
        if any(is_case_base(base) for base in bases) or cases.intersection(bases):
            cases.add(node.name)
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
    """Findings for every `def test*` that is not a direct member of a
    TestCase subclass."""
    tree = ast.parse(source, filename=filename)
    parents = {child: node for node in ast.walk(tree)
               for child in ast.iter_child_nodes(node)}
    cases = case_class_names(tree)
    findings = []
    for node in ast.walk(tree):
        if not (isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef))
                and node.name.startswith(TEST_PREFIX)):
            continue
        parent = parents[node]
        if not (isinstance(parent, ast.ClassDef) and parent.name in cases):
            findings.append('line %d: %s sits %s'
                            % (node.lineno, node.name, enclosing(parent)))
    return findings


def hidden_tests_in(tests_dir):
    """Findings of each test module in a directory that has any."""
    findings = {}
    for path in gate_modules(tests_dir):
        labels = hidden_tests(path.read_bytes(), str(path))
        if labels:
            findings[path.name] = labels
    return findings


def discovered_cases(module):
    """Number of test cases the unittest loader collects from a module."""
    return unittest.TestLoader().loadTestsFromModule(module).countTestCases()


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
            counts[path.stem] = discovered_cases(
                importlib.import_module(path.stem))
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


class LoaderViewControls(unittest.TestCase):
    """In-memory modules against the loader view."""

    def test_none_of_the_uncollectable_shapes_yields_a_test_case(self):
        for source, _expected in HIDDEN:
            with self.subTest(source=source):
                module = module_from_source(source, 'control')
                self.assertEqual(discovered_cases(module), 0)

    def test_collected_shapes_yield_their_hand_counted_cases(self):
        for source, cases in DISCOVERED:
            with self.subTest(source=source):
                module = module_from_source(source, 'control')
                self.assertEqual(discovered_cases(module), cases)

    def test_module_without_any_test_case_is_named(self):
        counts = {'helpers_only': discovered_cases(
            module_from_source(HELPERS_ONLY, 'control'))}
        self.assertEqual(counts, {'helpers_only': 0})
        self.assertEqual(modules_without_tests(counts), ['helpers_only'])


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
