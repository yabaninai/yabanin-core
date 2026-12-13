"""Verdict over a captured node:test TAP report (the dashboard-browser gate).

`node --test --test-reporter=tap` is the only evidence that a mandatory
suite ran, and a zero exit status does not vouch for the report: a wrapper
can exit 0 over a stream that a crash or a reporter change truncated or
mangled. A report evidences the run only when it is complete and says that
every test passed. Anything else is a refusal naming the first defect:

  - no `TAP version 13` line: another reporter's shape, or an empty capture;
  - a line that is not TAP, a result or a plan after the top-level plan, or a
    plan that does not count exactly the passing results above it (a suite
    has its own plan, one nesting level in);
  - a `not ok` result at any level, `Bail out!`, or a `# SKIP` / `# TODO`
    directive: node scores a skipped test and a passing todo as `ok`;
  - a missing or duplicated summary counter, a zero test count, a non-zero
    fail / cancelled / skipped / todo counter, or counters that disagree
    with the results.

Lines before the version line must be blank or npm's own banner (`>`).
A result's YAML block is skipped whole: the error text it quotes can hold
lines shaped like results or counters.

The shape is node 22's, the version CI pins; another shape fails by name.
Usage: `tap_report.py <report>` exits 0 with no output when the report
evidences the run, and exits 1 with the reason on stdout otherwise.
"""
import re
import sys
from pathlib import Path

RESULT = re.compile(r"( *)(not ok|ok) ([1-9][0-9]*)(?: - (.*))?")
PLAN = re.compile(r"( *)1\.\.([0-9]+)")
COUNTER = re.compile(r"# (tests|suites|pass|fail|cancelled|skipped|todo)(?: (\S*))?")
TYPE = re.compile(r"(?:type|'type'|\"type\")\s*:\s*(.*)")
# A test whose name carries the marker is refused as well: TAP cannot tell
# the two apart, and node does not escape "#" in names.
DIRECTIVE = re.compile(r"\s# *(SKIP|TODO)(\s|$)")
VERSION = "TAP version 13"
INDENT = 4
COUNTERS = ("tests", "suites", "pass", "fail", "cancelled", "skipped", "todo")
MUST_BE_ZERO = ("fail", "cancelled", "skipped", "todo")
SKIP_OR_TODO = "a suite skipped itself or is marked todo; a mandatory browser suite must run or fail"


class Refused(Exception):
    """The report cannot evidence a run; the message names the first defect."""


def refuse(reason):
    raise Refused(reason)


def indent_of(line):
    return len(line) - len(line.lstrip(" "))


class TapReport:
    """One pass over the report: feed() every line, then finish()."""

    def __init__(self, spec=None):
        self.spec = str(Path(spec).resolve()) if spec else None
        self.started = False
        self.block = None     # indentation of the YAML block being skipped
        self.last_result = None
        self.block_lines = []
        self.passing = {}     # nesting level -> `ok` results since that level's last plan
        self.pending_parent = None
        self.result_types = {"test": 0, "suite": 0}
        self.last_has_nested = False
        self.results = 0      # every result, at every level
        self.plan = None      # the top-level plan, once read
        self.summary = {}

    def feed(self, line):
        if self.block is not None:
            self._block_line(line)
        elif not self.started:
            self._start(line)
        else:
            if line.strip() == "---":
                if self.last_result is None or indent_of(line) != self.last_result + 2:
                    refuse("a YAML block is not attached to its TAP result")
                self.block = indent_of(line)
                self.block_lines = []
                return
            if self.last_result is not None:
                refuse("a TAP result has no diagnostic block")
            self.last_result = None
            self._tap(line)

    def _block_line(self, line):
        if indent_of(line) != self.block or line.strip() != "...":
            self.block_lines.append(line)
            return
        kind = self._diagnostic_type()
        if kind == "suite" and not self.last_has_nested:
            refuse("a suite result has no nested plan")
        self.result_types[kind] += 1
        self.block = None
        self.block_lines = []
        self.last_result = None

    def _diagnostic_type(self):
        types = [TYPE.fullmatch(value.strip()) for value in self.block_lines
                 if indent_of(value) == self.block]
        types = [match.group(1) for match in types if match]
        if len(types) != 1 or types[0] not in ("test", "'test'", "suite", "'suite'"):
            refuse("a TAP diagnostic must have exactly one unambiguous result type")
        return types[0].strip("'")

    def _start(self, line):
        stripped = line.strip()
        if stripped == VERSION:
            self.started = True
        elif stripped and not stripped.startswith(">"):
            refuse(f"not a TAP report: {stripped!r} precedes {VERSION}")

    def _tap(self, line):
        stripped = line.strip()
        if not stripped or stripped.startswith("#"):
            if line.startswith("#"):
                self._count(line)
        else:
            self._point(line)

    def _count(self, line):
        counter = COUNTER.fullmatch(line)
        if not counter:
            return  # "# Subtest: ..." carries no count
        name, value = counter.groups()
        if name in self.summary:
            refuse(f"the TAP summary counts {name!r} twice")
        if value is None or not value.isascii() or not value.isdigit():
            refuse(f"no test ran: the TAP summary line {line!r} is not a count")
        self.summary[name] = int(value)

    def _point(self, line):
        stripped = line.strip()
        if stripped.startswith("Bail out!"):
            refuse(f"the run bailed out: {stripped!r}")
        plan = PLAN.fullmatch(line)
        if plan:
            self._plan(plan)
            return
        result = RESULT.fullmatch(line)
        if not result:
            refuse(f"not a TAP line: {stripped!r}")
        self._result(result)

    def _result(self, result):
        indent, status, _, title = result.groups()
        line = result.group(0).strip()
        if self.plan is not None:
            refuse(f"a result follows the top-level plan: {line!r}")
        if DIRECTIVE.search(title or ""):
            refuse(f"{SKIP_OR_TODO}: {line!r}")
        if status != "ok":
            refuse(f"a test failed: {line!r}")
        if self.spec and title == self.spec and not indent:
            refuse(f"no test ran in requested spec: {self.spec}")
        self.results += 1
        level = self._level(indent)
        self._no_unplanned_children(level)
        self.last_has_nested = self.pending_parent is not None
        if self.last_has_nested and self.pending_parent != level:
            refuse("a nested TAP plan must be followed by its parent result")
        self.pending_parent = None
        self.last_result = len(indent)
        self.passing[level] = self.passing.get(level, 0) + 1

    def _plan(self, plan):
        indent, count = plan.group(1), int(plan.group(2))
        line = plan.group(0).strip()
        if self.plan is not None:
            refuse(f"a plan follows the top-level plan: {line!r}")
        level = self._level(indent)
        self._no_unplanned_children(level)
        counted = self.passing.pop(level, 0)
        if counted != count:
            refuse(f"the TAP plan {line} does not count its {counted} passing results")
        if count == 0 and level:
            refuse(f"no test ran: the nested TAP plan {line} declares no test")
        if indent == "" and count == 0:
            refuse(f"no test ran: the TAP plan {line} declares no test")
        if self.pending_parent is not None:
            refuse("a nested TAP plan has no enclosing result")
        if level:
            self.pending_parent = level - 1
        if indent == "":
            self.plan = count

    def _no_unplanned_children(self, level):
        if any(depth > level for depth in self.passing):
            refuse("results of a suite have no plan: the report is truncated")

    def _level(self, indent):
        if len(indent) % INDENT:
            refuse(f"{len(indent)} spaces of indentation is not a TAP nesting level (a multiple of {INDENT})")
        return len(indent) // INDENT

    def finish(self):
        if not self.started:
            refuse(f"the report carries no {VERSION} line")
        if self.block is not None:
            refuse("the report ends inside a result's YAML block")
        if self.last_result is not None:
            refuse("a TAP result has no diagnostic block")
        if self.plan is None:
            refuse("the report carries no top-level plan")
        if self.passing:
            refuse("results of a suite have no plan: the report is truncated")
        if self.pending_parent is not None:
            refuse("a nested TAP plan has no enclosing result")
        self._summary_complete()
        self._summary_agrees()

    def _summary_complete(self):
        for name in COUNTERS:
            if name not in self.summary:
                refuse(f"no test ran: the TAP summary has no '# {name}' line")
        if self.summary["tests"] < 1:
            refuse("no test ran: the TAP summary must count at least one test")
        for name in MUST_BE_ZERO:
            if self.summary[name]:
                refuse(f"the TAP summary counts {name} {self.summary[name]}: the run was not a clean pass")

    def _summary_agrees(self):
        for name, actual in ("suite", self.result_types["suite"]), ("test", self.result_types["test"]):
            count_name = "tests" if name == "test" else "suites"
            if self.summary[count_name] != actual:
                refuse(f"the TAP summary counts {count_name} {self.summary[count_name]}; the report holds {actual}")
        counted = self.summary["tests"] + self.summary["suites"]
        if counted != self.results:
            refuse(f"the TAP summary counts {counted} tests and suites; the report holds {self.results} results")
        if self.summary["pass"] != self.summary["tests"]:
            refuse(f"the TAP summary counts {self.summary['pass']} passing of {self.summary['tests']} tests")


def read_report(path):
    """The captured report, or a refusal naming why it could not be read."""
    try:
        return Path(path).read_bytes().decode("utf-8", errors="replace")
    except OSError as error:
        refuse(f"the captured TAP report could not be read: {error}")


def verdict(text, spec=None):
    """None when `text` evidences a complete passing run, else why it does not."""
    report = TapReport(spec)
    try:
        for line in text.split("\n"):
            report.feed(line)
        report.finish()
    except Refused as refusal:
        return str(refusal)
    return None


def main(argv):
    if len(argv) != 2:
        print("usage: tap_report.py <report>")
        return 2
    try:
        reason = verdict(read_report(argv[1]))
    except Refused as refusal:
        reason = str(refusal)
    if reason:
        print(reason)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
