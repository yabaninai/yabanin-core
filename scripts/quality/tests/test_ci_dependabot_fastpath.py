"""Job-selection controls for the dependency-bot pull request fast path.

The suite parses the real CI workflow and evaluates its job-level `if:`
expressions for sample events; the conditions are never copied here.
"""

import copy
import re
import unittest
from pathlib import Path
from unittest import mock

import yaml

ROOT = Path(__file__).resolve().parents[3]
WORKFLOW = ROOT / ".github/workflows/ci.yml"

# Hand-counted job groups of the workflow before the fast path existed.
EVERY_PUSH_JOB = {
    "ci", "policies", "lint", "helm", "docs-site", "docs-lang",
    "dashboard", "python-sdk", "node-sdk",
}
PR_ONLY = {"quality-changed", "integration"}
NIGHTLY_ONLY = {"integration-nightly"}
EVERY_PR_JOB = EVERY_PUSH_JOB | PR_ONLY
NIGHTLY = EVERY_PUSH_JOB | NIGHTLY_ONLY
QUICK_JOBS = {"policies", "lint", "docs-lang"}

# Hand-recorded triggers of the workflow, unchanged by the fast path.
TRIGGERS = {
    "push": {"branches": ["main"]},
    "pull_request": {"branches": ["main"]},
    "schedule": [{"cron": "15 3 * * *"}],
    "workflow_dispatch": None,
}

# Pull request activities that each run the pull request jobs.
PR_ACTIONS = ("opened", "synchronize", "reopened")

# Nesting levels of `!`, `(` and `contains()` an expression may reach; deeper
# fails closed instead of exhausting the Python stack.
MAX_DEPTH = 32
# The Actions parser rejects a longer expression before reading any of it.
MAX_LENGTH = 21000

_NAN = float("nan")
_TOKEN = re.compile(
    r"&&|\|\||==|!=|!|\(|\)|,|'[^']*'|"
    r"[A-Za-z_][A-Za-z0-9_\-]*(?:\.[A-Za-z_][A-Za-z0-9_\-]*|\.\*)*"
)
_BOOL_TAG = "tag:yaml.org,2002:bool"
# PyYAML's boolean spellings minus `on`, which stays the text `"on"`.
_BOOL = re.compile(
    r"^(?:yes|Yes|YES|no|No|NO|true|True|TRUE|false|False|FALSE"
    r"|off|Off|OFF)$"
)


class UnsupportedExpression(ValueError):
    """The evaluator met a token, context or form outside its bounded scope."""


class InvalidWorkflow(ValueError):
    """Workflow YAML that a reader must not trust, such as a duplicate key."""


class _WorkflowLoader(yaml.SafeLoader):
    """Keeps a plain `on` the text `"on"`, like a quoted one, and rejects
    duplicate mapping keys instead of silently keeping the last value."""

    yaml_implicit_resolvers = {
        first: [(_BOOL_TAG, _BOOL) if tag == _BOOL_TAG else (tag, pattern)
                for tag, pattern in resolvers]
        for first, resolvers in yaml.SafeLoader.yaml_implicit_resolvers.items()
    }

    def construct_mapping(self, node, deep=False):
        keys = [self.construct_object(key) for key, _ in node.value]
        if len(set(keys)) != len(keys):
            raise InvalidWorkflow(f"duplicate mapping key at {node.start_mark}")
        return super().construct_mapping(node, deep)


class _FilteredArray(list):
    """An array that an explicit `*` selected. GitHub maps the attribute that
    follows over such an array only; a plain array has no attributes."""


def _utf16_units(text):
    """Length as the Actions parser counts it: UTF-16 code units."""
    return len(text.encode("utf-16-le")) // 2


def _lex(expression):
    """Yield tokens on demand so a rejected prefix leaves its tail unread."""
    text = expression.strip()
    position = 0
    while position < len(text):
        if text[position].isspace():
            position += 1
            continue
        match = _TOKEN.match(text, position)
        if match is None:
            raise UnsupportedExpression(
                f"unsupported token at {position} in {expression!r}")
        yield match.group()
        position = match.end()


class _TokenStream:
    """The current token and one of lookahead over the lazy lexer."""

    def __init__(self, tokens):
        self._tokens = iter(tokens)
        self.current = next(self._tokens, None)
        self.following = next(self._tokens, None)

    def take(self):
        """Consume the current token."""
        self.current = self.following
        self.following = next(self._tokens, None)


def evaluate(expression, github):
    """Evaluate one job-level `if:` expression to True or False.

    Supported: string literals, `github.*` paths with `*` segments,
    `contains()`, `==`, `!=`, `!`, `&&`, `||` and parentheses. Any other
    token, context or function raises instead of guessing, as do an
    expression nested deeper than `MAX_DEPTH` or longer than `MAX_LENGTH`.
    The operands of `!`, `&&` and `||` must be booleans and both sides are
    always evaluated; the workflow uses no truthiness or short-circuit.
    """
    if not isinstance(expression, str):
        raise UnsupportedExpression(f"condition is not a string: {expression!r}")
    if _utf16_units(expression) > MAX_LENGTH:
        raise UnsupportedExpression(
            f"expression longer than {MAX_LENGTH} UTF-16 code units")
    stream = _TokenStream(_lex(expression))
    value = _or(stream, github, 0)
    if stream.current is not None or not isinstance(value, bool):
        raise UnsupportedExpression(expression)
    return value


def _nest(depth):
    """The depth one nesting level further in, or fail closed."""
    if depth >= MAX_DEPTH:
        raise UnsupportedExpression(f"nesting deeper than {MAX_DEPTH}")
    return depth + 1


def _or(stream, github, depth):
    value = _and(stream, github, depth)
    while stream.current == "||":
        stream.take()
        right = _and(stream, github, depth)
        value = _boolean(value) or _boolean(right)
    return value


def _and(stream, github, depth):
    value = _comparison(stream, github, depth)
    while stream.current == "&&":
        stream.take()
        right = _comparison(stream, github, depth)
        value = _boolean(value) and _boolean(right)
    return value


def _comparison(stream, github, depth):
    left = _primary(stream, github, depth)
    operator = stream.current
    if operator not in ("==", "!="):
        return left
    stream.take()
    equal = _equal(left, _primary(stream, github, depth))
    return equal if operator == "==" else not equal


def _primary(stream, github, depth):
    token = stream.current
    if token == "!":
        stream.take()
        return not _boolean(_primary(stream, github, _nest(depth)))
    if token == "(":
        stream.take()
        value = _or(stream, github, _nest(depth))
        if stream.current != ")":
            raise UnsupportedExpression("unclosed parenthesis")
        stream.take()
        return value
    if token is None or token in ("&&", "||", "==", "!=", ")", ","):
        raise UnsupportedExpression(f"expected a value, found {token!r}")
    if stream.following == "(":
        return _call(stream, github, depth)
    stream.take()
    if token.startswith("'"):
        return token[1:-1]
    if not token.startswith("github."):
        raise UnsupportedExpression(f"unsupported context: {token}")
    return _lookup(github, token.split(".")[1:])


def _call(stream, github, depth):
    if stream.current != "contains":
        raise UnsupportedExpression(f"unsupported function: {stream.current}")
    depth = _nest(depth)
    stream.take()
    stream.take()
    search = _or(stream, github, depth)
    if stream.current != ",":
        raise UnsupportedExpression("contains() needs two arguments")
    stream.take()
    item = _or(stream, github, depth)
    if stream.current != ")":
        raise UnsupportedExpression("unclosed contains()")
    stream.take()
    return _contains(search, item)


def _contains(search, item):
    """Case-insensitive substring or, for an array, member match. Actions
    reads null as the empty string; an empty array has no member."""
    if not isinstance(item, str):
        raise UnsupportedExpression("contains() item must be a string")
    if isinstance(search, list):
        return any(
            isinstance(element, str) and element.lower() == item.lower()
            for element in search)
    if search is None or isinstance(search, str):
        return item.lower() in (search or "").lower()
    raise UnsupportedExpression("contains() search must be a string or array")


def _boolean(value):
    if not isinstance(value, bool):
        raise UnsupportedExpression(f"expected a boolean, found {value!r}")
    return value


def _equal(left, right):
    if isinstance(left, list) or isinstance(right, list):
        raise UnsupportedExpression("array comparison")
    if isinstance(left, str) and isinstance(right, str):
        return left.lower() == right.lower()  # GitHub ignores case.
    if type(left) is type(right):
        return left == right
    return _number(left) == _number(right)


def _number(value):
    """GitHub coerces unlike types to a number before comparing."""
    if value is None or value == "":
        return 0.0
    if isinstance(value, bool):
        return float(value)
    try:
        return float(value)
    except ValueError:
        return _NAN


def _lookup(github, segments):
    value = github
    for segment in segments:
        value = _attribute(value, segment)
    return value


def _attribute(value, segment):
    """Missing attributes read as null; the attribute after `*` maps over
    every array member, while a plain array reads as null."""
    if segment == "*":
        return _filtered(value)
    if isinstance(value, _FilteredArray):
        return [
            member.get(segment) if isinstance(member, dict) else None
            for member in value
        ]
    if isinstance(value, dict):
        return value.get(segment)
    if value is None or isinstance(value, list):
        return None
    raise UnsupportedExpression("attribute access on a scalar")


def _filtered(value):
    """The array `*` selects, empty where the input is absent."""
    if value is None:
        return _FilteredArray()
    if isinstance(value, list):
        return _FilteredArray(value)
    raise UnsupportedExpression("`*` outside an array")


def load_workflow(text):
    """Parse workflow text with the guarded loader."""
    return yaml.load(text, Loader=_WorkflowLoader)


def selected_jobs(workflow, event):
    """Job ids the workflow runs for one sample event."""
    github = {
        "event_name": event["event_name"],
        "actor": event["actor"],
        "event": event["event"],
    }
    selected = set()
    for job_id, job in workflow["jobs"].items():
        condition = job.get("if")
        if condition is None or evaluate(condition, github):
            selected.add(job_id)
    return selected


def jobs_with_needs(workflow):
    """Job ids that wait for another job through `needs:`."""
    return {job_id for job_id, job in workflow["jobs"].items() if "needs" in job}


def trigger_map(workflow):
    """The workflow's `on:` block, found only under the actual `"on"` key."""
    return workflow.get("on")


def pull_request(author, actor=None, labels=(), action="opened"):
    return {
        "event_name": "pull_request",
        "actor": actor or author,
        "event": {
            "action": action,
            "pull_request": {
                "user": {"login": author},
                "labels": [{"name": name} for name in labels],
            },
        },
    }


def other_event(event_name):
    return {
        "event_name": event_name,
        "actor": "octocat",
        "event": {"ref": "refs/heads/main"},
    }


class WorkflowLoadingTest(unittest.TestCase):
    def setUp(self):
        self.text = WORKFLOW.read_text(encoding="utf-8")
        self.lines = self.text.splitlines(keepends=True)
        self.workflow = load_workflow(self.text)
        self.trigger = self.lines.index("on:\n")

    def rewritten(self, replacement):
        """The workflow text with its top-level `on:` line replaced."""
        lines = self.lines[:]
        lines[self.trigger] = replacement
        return "".join(lines)

    def test_plain_and_quoted_on_are_the_same_trigger_key(self):
        for spelling in ("on:\n", '"on":\n'):
            with self.subTest(spelling):
                workflow = load_workflow(self.rewritten(spelling))
                self.assertEqual(trigger_map(workflow), TRIGGERS)
                self.assertNotIn(True, workflow)

    def test_known_red_true_is_not_the_trigger_key(self):
        workflow = load_workflow(self.rewritten("true:\n"))
        self.assertIn(True, workflow)
        self.assertIsNone(trigger_map(workflow))

    def test_known_red_conflicting_on_blocks_are_rejected(self):
        for spelling in ("on:", '"on":'):
            with self.subTest(spelling):
                text = f"{spelling} {{pull_request: {{branches: [release]}}}}\n"
                with self.assertRaises(InvalidWorkflow):
                    load_workflow(text + self.text)

    def test_known_red_duplicate_job_condition_is_rejected(self):
        condition = self.workflow["jobs"]["ci"]["if"]
        lines = self.lines[:]
        lines.insert(lines.index(f"    if: {condition}\n"),
                     "    if: github.event_name == 'push'\n")
        with self.assertRaises(InvalidWorkflow):
            load_workflow("".join(lines))


class JobSelectionTest(unittest.TestCase):
    def setUp(self):
        self.workflow = load_workflow(WORKFLOW.read_text(encoding="utf-8"))

    def assertSelection(self, workflow, event, expected):
        self.assertEqual(selected_jobs(workflow, event), expected)

    def assertSelectionFails(self, workflow, event, expected):
        with self.assertRaises(AssertionError):
            self.assertSelection(workflow, event, expected)

    def with_condition(self, job_id, condition):
        """A deep copy whose job carries `condition`; None deletes it."""
        mutated = copy.deepcopy(self.workflow)
        if condition is None:
            mutated["jobs"][job_id].pop("if", None)
        else:
            mutated["jobs"][job_id]["if"] = condition
        return mutated

    def test_workflow_defines_the_known_jobs(self):
        self.assertEqual(set(self.workflow["jobs"]), EVERY_PR_JOB | NIGHTLY_ONLY)

    def test_workflow_defines_the_known_triggers(self):
        self.assertEqual(trigger_map(self.workflow), TRIGGERS)

    def test_no_job_declares_needs(self):
        # A job that `needs:` a skipped job is skipped itself, which
        # selected_jobs, judging every job on its own, does not model.
        self.assertEqual(jobs_with_needs(self.workflow), set())
        mutated = copy.deepcopy(self.workflow)
        mutated["jobs"]["policies"]["needs"] = "ci"
        self.assertEqual(jobs_with_needs(mutated), {"policies"})

    def test_event_matrix(self):
        pulls = [
            ("dependabot, unlabeled",
             {"author": "dependabot[bot]", "labels": ["dependencies"]},
             QUICK_JOBS),
            ("dependabot, full-ci",
             {"author": "dependabot[bot]", "labels": ["full-ci"]}, EVERY_PR_JOB),
            ("dependabot, look-alike labels",
             {"author": "dependabot[bot]",
              "labels": ["full-ci-dry-run", "skip-full-ci"]}, QUICK_JOBS),
            ("human, unlabeled", {"author": "octocat"}, EVERY_PR_JOB),
            ("human, full-ci",
             {"author": "octocat", "labels": ["full-ci"]}, EVERY_PR_JOB),
        ]
        for name, payload, expected in pulls:
            for action in PR_ACTIONS:
                with self.subTest(f"{name}, {action}"):
                    self.assertSelection(
                        self.workflow, pull_request(action=action, **payload),
                        expected)
        others = [
            ("push to main", "push", EVERY_PUSH_JOB),
            ("nightly schedule", "schedule", NIGHTLY),
            ("workflow_dispatch", "workflow_dispatch", NIGHTLY),
        ]
        for name, event_name, expected in others:
            with self.subTest(name):
                self.assertSelection(
                    self.workflow, other_event(event_name), expected)

    def test_retriggered_bot_pull_requests(self):
        # The author decides the fast path, whatever the activity, the
        # triggering actor or when the label arrived.
        rows = [
            ("maintainer pushes",
             pull_request("dependabot[bot]", actor="octocat",
                          action="synchronize"), QUICK_JOBS),
            ("maintainer pushes full-ci",
             pull_request("dependabot[bot]", actor="octocat", labels=["full-ci"],
                          action="synchronize"), EVERY_PR_JOB),
            ("reopened unlabeled",
             pull_request("dependabot[bot]", action="reopened"), QUICK_JOBS),
            ("reopened after labeling",
             pull_request("dependabot[bot]", labels=["full-ci"],
                          action="reopened"), EVERY_PR_JOB),
        ]
        for name, event, expected in rows:
            with self.subTest(name):
                self.assertSelection(self.workflow, event, expected)

    def test_known_red_each_heavy_job_needs_the_condition(self):
        dependabot = pull_request("dependabot[bot]")
        for job_id in sorted(EVERY_PR_JOB - QUICK_JOBS):
            with self.subTest(job_id=job_id):
                self.assertSelectionFails(
                    self.with_condition(job_id, None), dependabot, QUICK_JOBS)

    def test_known_red_label_lookup_needs_the_object_filter(self):
        labeled = pull_request("dependabot[bot]", labels=["full-ci"])
        for job_id in sorted(EVERY_PR_JOB - QUICK_JOBS):
            with self.subTest(job_id):
                condition = self.workflow["jobs"][job_id]["if"].replace(
                    "labels.*.name", "labels.name")
                unfiltered = self.with_condition(job_id, condition)
                self.assertSelectionFails(unfiltered, labeled, EVERY_PR_JOB)

    def test_known_red_misplaced_or_wrong_condition(self):
        always = self.workflow["jobs"]["ci"]["if"]
        pr_only = self.workflow["jobs"]["integration"]["if"]
        author = "github.event.pull_request.user.login != 'dependabot[bot]'"
        rows = [
            ("author term negated", "ci",
             always.replace(author, author.replace("!=", "==")),
             pull_request("octocat"), EVERY_PR_JOB),
            ("author term removed", "ci",
             always.replace(author + " || ", ""),
             pull_request("octocat"), EVERY_PR_JOB),
            ("null read as absent", "ci",
             always + " && !contains(github.event.pull_request.labels.name, '')",
             pull_request("octocat"), EVERY_PR_JOB),
            ("synchronize deselected", "ci",
             always + " && github.event.action != 'synchronize'",
             pull_request("octocat", action="synchronize"), EVERY_PR_JOB),
            ("labeled bot synchronize deselected", "ci",
             always + " && github.event.action != 'synchronize'",
             pull_request("dependabot[bot]", labels=["full-ci"],
                          action="synchronize"), EVERY_PR_JOB),
            ("reopened after labeling deselected", "ci",
             always + " && github.event.action != 'reopened'",
             pull_request("dependabot[bot]", labels=["full-ci"],
                          action="reopened"), EVERY_PR_JOB),
            ("job dropped from push", "ci", "github.event_name == 'pull_request'",
             other_event("push"), EVERY_PUSH_JOB),
            ("pr-only condition lost", "integration", always,
             other_event("push"), EVERY_PUSH_JOB),
            ("nightly dropped from schedule", "integration-nightly",
             "github.event_name == 'workflow_dispatch'",
             other_event("schedule"), NIGHTLY),
            ("label name mistyped", "quality-changed",
             pr_only.replace("'full-ci'", "'fullci'"),
             pull_request("dependabot[bot]", labels=["full-ci"]), EVERY_PR_JOB),
        ]
        for name, job_id, condition, event, expected in rows:
            with self.subTest(name):
                self.assertSelection(self.workflow, event, expected)
                self.assertSelectionFails(
                    self.with_condition(job_id, condition), event, expected)

    def test_known_red_unsupported_expression_fails_closed(self):
        for expression in (
            "${{ always() }}",
            "always() && github.event_name == 'push'",
            "success() || github.event_name == 'push'",
            "hashFiles('**') != ''",
            "env.FOO == 'x'",
            "github.event.number > 1",
            "github.event.head.ref ~= 'refs/'",
            "!contains(github.event.pull_request.labels.*.name, 'x') && 1",
            "github.event_name",
            "!'a' == 'a'",
            "job.status == 'success'",
        ):
            with self.subTest(expression):
                workflow = {"jobs": {"job": {"if": expression}}}
                with self.assertRaises(UnsupportedExpression):
                    selected_jobs(workflow, other_event("push"))

    def test_known_red_excessive_nesting_fails_closed(self):
        # Far deeper than the Python stack allows, so each nesting form must
        # end as UnsupportedExpression rather than RecursionError. The
        # contains form stays below the length limit at its depth.
        within = "(" * MAX_DEPTH + "'a' == 'a'" + ")" * MAX_DEPTH
        self.assertIs(evaluate(within, {}), True)
        for opener, closer, depth in (("(", ")", 5000), ("!", "", 5000),
                                      ("contains(", ", 'a')", 1000)):
            with self.subTest(opener):
                expression = opener * depth + "'a' == 'a'" + closer * depth
                with self.assertRaisesRegex(
                        UnsupportedExpression, f"nesting deeper than {MAX_DEPTH}"):
                    evaluate(expression, {})

    def test_known_red_deep_item_fails_before_its_tail_is_tokenized(self):
        chain = "contains('a', " * 1000 + "'a'" + ")" * 1000
        self.assertLess(_utf16_units(chain), MAX_LENGTH)
        produced = []
        lexer = _lex

        def counting(expression):
            for token in lexer(expression):
                produced.append(token)
                yield token

        with mock.patch.dict(globals(), {"_lex": counting}):
            with self.assertRaisesRegex(
                    UnsupportedExpression, f"nesting deeper than {MAX_DEPTH}"):
                evaluate(chain, {})
        # Thirty-two nested calls of four tokens, the `contains` that trips
        # the limit and its lookahead; an eager lexer would yield 5001.
        self.assertLessEqual(len(produced), 4 * MAX_DEPTH + 2)

    def test_expression_length_counts_utf16_code_units(self):
        head, tail = "'a' == '", "'"
        room = MAX_LENGTH - len(head) - len(tail)
        exact = head + "a" * room + tail
        astral = head + "\U0001D11E" * (room // 2 + 1) + tail
        self.assertLess(len(astral), MAX_LENGTH)
        self.assertIs(evaluate(exact, {}), False)
        for name, expression in (("one unit over", exact[:-1] + "a'"),
                                 ("whitespace stripped later", exact + " "),
                                 ("astral characters", astral)):
            with self.subTest(name):
                with self.assertRaisesRegex(
                        UnsupportedExpression, f"longer than {MAX_LENGTH}"):
                    evaluate(expression, {})

    def test_overlength_expression_never_reaches_the_lexer(self):
        lexer = mock.Mock()
        with mock.patch.dict(globals(), {"_lex": lexer}):
            with self.assertRaisesRegex(
                    UnsupportedExpression, f"longer than {MAX_LENGTH}"):
                evaluate("'" + "a" * MAX_LENGTH + "'", {})
        lexer.assert_not_called()

    def test_evaluator_matches_github_expression_semantics(self):
        github = {"event": {"pull_request": {"labels": [
            {"name": "Full-CI"}, {"name": "bug"}]}}}
        rows = [
            ("'a' == 'a' && !('a' == 'b')", {}, True),
            ("'a' == 'a' || 'b' == 'c' && 'd' == 'e'", {}, True),
            ("('a' == 'a' || 'b' == 'c') && 'd' == 'e'", {}, False),
            ("'a' != 'a'", {}, False),
            ("'Full-CI' == 'full-ci'", {}, True),
            ("'Full-CI' != 'full-ci'", {}, False),
            ("contains(github.event.pull_request.labels.*.name, 'full-ci')",
             github, True),
            ("contains(github.event.pull_request.labels.*.name, 'enhancement')",
             github, False),
            ("contains(github.event.pull_request.labels.*.name, '')", github, False),
            ("contains(github.event.pull_request.labels.name, 'full-ci')",
             github, False),
            ("contains(github.event.pull_request.labels.name, '')", github, True),
            ("contains('Full-CI label', 'full-ci')", {}, True),
            ("contains(github.event.missing.*.name, 'x')", {}, False),
            ("contains(github.event.missing.*.name, '')", {}, False),
            ("contains(github.event.missing, '')", {}, True),
            ("github.event.missing != 'x'", {}, True),
            ("github.event.missing == ''", {}, True),
        ]
        for expression, context, expected in rows:
            with self.subTest(expression):
                self.assertIs(evaluate(expression, context), expected)


if __name__ == "__main__":
    unittest.main()
