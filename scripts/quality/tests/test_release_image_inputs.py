"""Release image input controls: epoch-derived shadow day, pinned cosign install.

Both controls read the actual sources instead of a copy:

- the shadow control validates narrow source shapes, then runs trusted equivalents
  against a sample Alpine /etc/shadow on disposable /etc, /home and /tmp roots,
  and checks each stage's epoch guard using a trusted equivalent, under the
  host shell and, when busybox is present, under the host's busybox applets
  (the image's tool family; the binary is the host's, so its version can
  differ from the image's). Extracted Dockerfile text is never executed;
- the workflow control parses every job that starts a cosign subcommand and
  requires a commit-SHA-pinned sigstore/cosign-installer step that always
  runs and fails loudly, earlier in the same job than every registry push
  and cosign step, and no step-level `if` on those steps that could run
  one after a failed install.

Known-red controls remove the shadow rewrite or the installer from the
current inputs in memory; neither requires a Git checkout.
Missing shell tooling is never a pass: the host shell is required, and an
absent busybox is reported as a skip. Nothing here builds the image:
matching platform manifest and config digests across rebuilds stay a
release-time check; the published index digest differs per build because the
attestation manifest carries wall-clock timestamps.
"""

import os
import re
import shlex
import shutil
import stat
import subprocess
import tempfile
import unittest
from itertools import product
from pathlib import Path
from unittest import mock

import yaml

ROOT = Path(__file__).resolve().parents[3]
WORKFLOW = ".github/workflows/release.yml"
DOCKERFILE = "Dockerfile"

INSTALLER = re.compile(r"^sigstore/cosign-installer@([0-9a-f]{40})$")
# Quoted text that cannot run a command: single quotes never expand, and
# these double quotes hold no $(...) or backtick.
QUOTED = re.compile(r'"[^"$`]*"|' + r"'[^']*'")
# The character before a `#` that keeps it literal: part of `${#var}` or `$#`.
NOT_COMMENT = re.compile(r"[\w{$]")
# A cosign subcommand where a command starts: after whitespace or an
# operator such as && or $(, optionally through a path like /usr/bin/cosign.
COSIGN_COMMAND = re.compile(r"(?:^|[\s;&|(!`])(?:\S*/)?cosign\s+[\w-]")
# A registry write where a command starts.
PUBLISH_COMMAND = re.compile(r"(?:^|[\s;&|(!`])docker\s+(?:image\s+)?push\b")
# A command that executes the text in its quotes: a shell run with a script
# flag (also under sudo, env or xargs) or eval.
NESTED_CODE = re.compile(
    r"(?:^|[\s;&|(!`])(?:"
    r"(?:\S*/)?(?:ba|da|z|k|a)?sh(?:\s+[\w=./=-]+)*\s+-[a-z]*c[a-z]*\b"
    r"|eval\b)"
)
# An absolute path starting a token (the lone `/` of a division is skipped).
ABSOLUTE_PATH = re.compile(r"(?<![\w$\"'])/(?=\S)\S+")
SCRATCH = re.compile(r"> (\S+)")
GUARD_RUN = 'RUN case "${SOURCE_DATE_EPOCH:-}" in'
GUARD_SHAPE = ('case "${SOURCE_DATE_EPOCH:-}" in         '
               "''|*[!0-9]*|0[0-9]*)             "
               'echo "FAIL: SOURCE_DATE_EPOCH must be an integer unix timestamp with no leading zero (got: \'${SOURCE_DATE_EPOCH:-}\')" >&2; '
               '            exit 1 ;;         esac')
REWRITE_SHAPE = ('&& awk -F: -v day="$((SOURCE_DATE_EPOCH / 86400))"         '
                 '\'BEGIN { OFS = ":" } $1 == "yabanin" { $3 = day } { print }\'         '
                 '/etc/shadow > /tmp/shadow.normalized     '
                 "&& grep -q '^yabanin:!' /tmp/shadow.normalized     "
                 '&& cat /tmp/shadow.normalized > /etc/shadow     '
                 '&& rm /tmp/shadow.normalized')
MTIME_SHAPE = ('find /etc /home /tmp \\( -path /etc/hosts -o -path /etc/resolv.conf \\) '
               '-prune -o         -exec touch -h -d "@${SOURCE_DATE_EPOCH}" {} +')
ACCOUNT_RUN_SHAPE = (
    'RUN addgroup -S yabanin && adduser -S yabanin -G yabanin     '
    '&& awk -F: -v day="$((SOURCE_DATE_EPOCH / 86400))"         '
    "'BEGIN { OFS = \":\" } $1 == \"yabanin\" { $3 = day } { print }'         "
    '/etc/shadow > /tmp/shadow.normalized     '
    "&& grep -q '^yabanin:!' /tmp/shadow.normalized     "
    '&& cat /tmp/shadow.normalized > /etc/shadow     '
    '&& rm /tmp/shadow.normalized     '
    '&& find /etc /home /tmp \\( -path /etc/hosts -o -path /etc/resolv.conf \\) '
    '-prune -o         -exec touch -h -d "@${SOURCE_DATE_EPOCH}" {} +'
)
TRUSTED_REWRITE = '''awk -F: -v day="$((SOURCE_DATE_EPOCH / 86400))" \\
    'BEGIN { OFS = ":" } $1 == "yabanin" { $3 = day } { print }' "$1" > "$2" &&
    grep -q '^yabanin:!' "$2" && cat "$2" > "$1" && rm "$2"'''

# Default Alpine baselayout rows, then the account that adduser -S creates.
# 20443 is a wall-clock day, the value a build on that day would record.
ALPINE_SHADOW = "".join(
    f"{user}:!::0:::::\n"
    for user in (
        "root", "bin", "daemon", "adm", "lp", "sync", "shutdown", "halt",
        "mail", "news", "uucp", "operator", "man", "postmaster", "cron", "ftp",
        "sshd", "at", "squid", "xfs", "cyrus", "vpopmail", "ntp", "smmsp",
        "guest", "nobody",
    )
)
BUILD_DAY = 20443
SAMPLE_SHADOW = ALPINE_SHADOW + f"yabanin:!:{BUILD_DAY}:0:99999:7:::\n"

# The disposable roots the mtime pass starts at, the file the rewrite
# changes in place and a directory nothing else touches.
SEEDED = ("etc", "etc/shadow", "home", "home/yabanin", "tmp")

# The only roots the mtime pass may start at, the words it must end with
# and the find primaries that write, remove or run something.
FIND_ROOTS = ("/etc", "/home", "/tmp")
TOUCH = ("-exec", "touch", "-h", "-d", "@${SOURCE_DATE_EPOCH}", "{}", "+")
FIND_ACTIONS = (
    "-exec", "-execdir", "-ok", "-okdir", "-delete",
    "-fprint", "-fprint0", "-fprintf", "-fls",
)
# Words of the find expression that only select. Any other word must be a
# plain operand (a path, a name or a type letter): it starts with no `-`, so
# it is not an option such as -L, and no shell operator, expansion, redirect,
# brace, tilde or glob can be spelled from its characters.
FIND_PREDICATES = (
    "(", ")", "-path", "-prune", "-o", "-a", "-not", "!", "-type", "-name",
    "-maxdepth", "-mindepth", "-xdev",
)
FIND_OPERAND = re.compile(r"[A-Za-z0-9_./:@][A-Za-z0-9_./:@-]*")

# Step names of the real promote job, in workflow order.
PUBLISH_STEP = "Publish, then assert the published digest"
SIGN_STEP = "Sign the published digest"
ATTEST_STEP = "Attach SBOM attestation"

BOOL_TAG = "tag:yaml.org,2002:bool"


def physical_lines(text):
    """Refuse whitespace and controls whose parsing differs from this scanner."""
    if text.startswith("\ufeff"):
        raise ValueError("Dockerfile UTF-8 BOM is unsupported")
    text = text.replace("\r\n", "\n")
    if re.search(r"[^\S \t\n]|[\x00-\x08\x0e-\x1f\x7f-\x9f]", text):
        raise ValueError("unsupported Dockerfile character")
    return text.split("\n")


def instructions(text):
    """Join default-escape continuations without inventing whitespace.

    Unsupported whitespace and controls are refused,
    as are escaped terminal backslashes and alternate escape directives.
    """
    joined = []
    current = ""
    for line in physical_lines(text):
        if line.lstrip(" \t").startswith("#"):
            if re.match(r"[ \t]*#[ \t]*escape[ \t]*=", line, re.IGNORECASE):
                raise ValueError("Dockerfile escape directive is unsupported")
            continue
        if not line.strip(" \t"):
            continue
        line = line.rstrip(" \t")
        if line.endswith("\\\\"):
            raise ValueError("escaped terminal backslash is unsupported")
        current += line if current else line.lstrip(" \t")
        if line.endswith("\\"):
            current = current[:-1]
            continue
        instruction = current.strip(" \t")
        if "<<" in instruction:
            raise ValueError("Dockerfile heredocs are unsupported")
        joined.append(instruction)
        current = ""
    if current:
        raise ValueError("unterminated Dockerfile continuation")
    return joined


def adduser_run(dockerfile_text):
    """The complete, bound account-creation and normalization RUN."""
    runs = [line for line in instructions(dockerfile_text) if "adduser -S yabanin" in line]
    if len(runs) != 1:
        raise ValueError(f"expected one adduser RUN, found {len(runs)}")
    if runs[0] != ACCOUNT_RUN_SHAPE:
        raise ValueError("adduser RUN has an unsupported command chain")
    return runs[0]


def shadow_rewrite(dockerfile_text):
    """The shadow rewrite from `awk` to `rm`, as written in the adduser RUN.

    Only /etc/shadow and one scratch file may be touched, so the test can
    redirect both and never reach the host.
    """
    run = adduser_run(dockerfile_text)
    missing = "adduser RUN carries no shadow rewrite before the mtime pass"
    if "&& awk " not in run or "&& find /etc /home" not in run:
        raise ValueError(missing)
    rewrite = run[run.index("&& awk "):run.index("&& find /etc /home")].strip()
    scratch = SCRATCH.search(rewrite)
    if scratch is None:
        raise ValueError("shadow rewrite writes no scratch file")
    if not {"/etc/shadow", scratch.group(1)} >= set(ABSOLUTE_PATH.findall(rewrite)):
        raise ValueError(f"shadow rewrite touches unexpected paths: {rewrite}")
    return rewrite


def run_rewrite(rewrite, shadow, epoch, interpreter, path):
    """Run a fixed equivalent only after an exact source-shape check."""
    if rewrite != REWRITE_SHAPE:
        raise ValueError("unsupported shadow rewrite shape")
    with tempfile.TemporaryDirectory(prefix="shadow-rewrite-") as td:
        scratch = Path(td) / "scratch"
        env = {"PATH": path, "SOURCE_DATE_EPOCH": str(epoch)}
        return subprocess.run(
            [interpreter, "-c", TRUSTED_REWRITE, "rewrite", str(shadow), str(scratch)],
            env=env, capture_output=True, text=True, timeout=60, cwd=td,
        )


def from_operands(line):
    """The base image and optional `AS name` of a FROM instruction, or
    None for any other instruction."""
    words = line.split()
    if not words or words[0].upper() != "FROM":
        return None
    return [word for word in words[1:] if not word.startswith("--")]


def is_epoch_guard(line):
    """True for the RUN instruction that validates SOURCE_DATE_EPOCH."""
    words = line.split(maxsplit=1)
    return (
        len(words) == 2 and words[0].upper() == "RUN"
        and words[1].startswith(GUARD_RUN[4:])
    )


def stages(dockerfile_text):
    """((stage index, label), instruction) in Dockerfile order.

    A stage starts at each FROM and is known by its index among the FROM
    instructions and by its label: the name of its AS clause, or of its
    base image when it has none. Two unnamed stages on one base image
    are two stages. What precedes the first FROM belongs to no stage.
    """
    numbered = []
    stage = None
    index = 0
    for line in instructions(dockerfile_text):
        operands = from_operands(line)
        if operands is not None:
            named = len(operands) == 3 and operands[1].upper() == "AS"
            stage = (index, operands[2] if named else operands[0])
            index += 1
        if stage is not None:
            numbered.append((stage, line))
    return numbered


def uses_epoch(line):
    """True for an instruction that reads SOURCE_DATE_EPOCH: its ARG
    declaration, a comment and the guard itself aside."""
    words = line.split(maxsplit=1)
    is_arg = bool(words) and words[0].upper() == "ARG"
    return (
        "SOURCE_DATE_EPOCH" in line and not is_arg
        and not is_epoch_guard(line) and not line.startswith("#")
    )


def stage_layout(dockerfile_text):
    """{stage: ([(position, shell text)] of its guard RUNs, position of its
    first epoch use)}, keyed by (stage index, label).

    Positions index the stage's own instructions; the use is None when the
    stage never reads the epoch.
    """
    grouped = {}
    for stage, line in stages(dockerfile_text):
        grouped.setdefault(stage, []).append(line)
    layout = {}
    for stage, lines in grouped.items():
        guards = [
            (i, line.split(maxsplit=1)[1])
            for i, line in enumerate(lines)
            if is_epoch_guard(line)
        ]
        layout[stage] = (guards, next(
            (i for i, line in enumerate(lines) if uses_epoch(line)), None
        ))
    return layout


def guard_problems(dockerfile_text):
    """(stage, problem) for every stage whose epoch guard is missing,
    duplicated, undeclared or placed after the stage first reads the epoch."""
    problems = []
    for stage, (guards, first_use) in stage_layout(dockerfile_text).items():
        if len(guards) != 1:
            problems.append((stage, f"{len(guards)} guards"))
        elif first_use is not None and guards[0][0] > first_use:
            problems.append((stage, "first use precedes the guard"))
    return problems + declaration_problems(dockerfile_text)


def declaration_problems(dockerfile_text):
    """A global or another stage's ARG does not declare it in this stage."""
    declared = set()
    problems = []
    for stage, line in stages(dockerfile_text):
        if re.fullmatch(r"(?i:ARG)[ \t]+SOURCE_DATE_EPOCH(?:=.*)?", line):
            declared.add(stage)
        elif is_epoch_guard(line) and stage not in declared:
            problems.append((stage, "epoch ARG not declared before guard"))
    return problems


def mtime_pass(dockerfile_text):
    """The mtime pass at the end of the adduser RUN, from `find` onwards."""
    run = adduser_run(dockerfile_text)
    if "&& find /etc /home" not in run:
        raise ValueError("adduser RUN carries no mtime pass after the rewrite")
    return run[run.index("&& find /etc /home") + len("&& "):].strip()


def find_words(command):
    """The mtime pass split into words, quotes and escapes honored and
    nothing expanded: a ValueError when it is not one `find` command.

    A line break is refused before the split: it ends a command in the
    shell, where the split would read only a blank.
    """
    if "\n" in command or "\r" in command:
        raise ValueError(f"mtime pass is not one line: {command}")
    try:
        words = shlex.split(command)
    except ValueError as error:
        raise ValueError(f"mtime pass does not tokenize: {error}") from None
    if words[:1] != ["find"]:
        raise ValueError(f"mtime pass is not a find command: {command}")
    return words


def find_start_points(words):
    """The start points of a `find` given as words: those before its first
    option, group or primary."""
    first = next(
        (i for i in range(1, len(words)) if words[i][:1] in ("-", "(", "!")),
        len(words),
    )
    return words[1:first]


def confined_expression(middle):
    """Nothing, once every word between the start points and the touch is
    a selecting predicate or a plain operand; a ValueError for any other.

    A word that is no known predicate must be a plain path, name or type letter: it
    names no `..` component, is no option such as -L or -follow, and no
    shell operator, expansion, redirect, brace, tilde or glob can be
    spelled from its characters.
    """
    for word in middle:
        if word in FIND_PREDICATES:
            continue
        if FIND_OPERAND.fullmatch(word) is None or ".." in word.split("/"):
            raise ValueError(f"mtime pass expression carries an unconfined word: {word!r}")


def confined_find(command):
    """The start points of the mtime pass, once it is the bounded `find`.

    A ValueError for anything else, so that a lone `/`, `..`, `~`, a
    relative directory or any other start point never reaches a shell,
    and neither does anything but a selecting predicate or a plain
    operand inside its expression: find must start at exactly /etc,
    /home and /tmp, every word before its one action must be confined,
    and that action must be the required touch.
    """
    words = find_words(command)
    starts = find_start_points(words)
    if sorted(starts) != sorted(FIND_ROOTS):
        raise ValueError(f"mtime pass starts outside {FIND_ROOTS}: {starts}")
    expression = words[len(starts) + 1:]
    actions = [word for word in expression if word in FIND_ACTIONS]
    if actions != ["-exec"] or tuple(expression[-len(TOUCH):]) != TOUCH:
        raise ValueError(f"mtime pass has another shape: {command}")
    confined_expression(expression[:-len(TOUCH)])
    return starts


def run_trusted_find(root, epoch, path, pruned):
    """Build argv exclusively from the fixed control and disposable root."""
    shape = re.sub(r"\\\([^)]*\\\)", "", MTIME_SHAPE) if pruned else MTIME_SHAPE
    words = shlex.split(shape)
    args = [root + word if word.startswith("/") else word for word in words[1:]]
    args[args.index("@${SOURCE_DATE_EPOCH}")] = f"@{epoch}"
    return subprocess.run(["find", *args], env={"PATH": path},
                          capture_output=True, text=True, timeout=60, cwd=root)


def run_mtime_pass(rewrite, command, scratch, epoch, interpreter, path):
    """Run trusted equivalents on disposable roots and report mtimes.

    The roots hold the shadow sample, with every mtime set one day after
    `epoch`. The result maps each seeded path and the scratch file to its
    mtime afterwards; a removed scratch file has no entry. `command` is
    refused before a directory is made or a process starts unless it matches
    the supported source shape or the known-red pruning control.
    """
    if rewrite != REWRITE_SHAPE or scratch != "tmp/shadow.normalized":
        raise ValueError("unsupported shadow rewrite shape")
    pruned = re.sub(r"\\\([^)]*\\\)", "", MTIME_SHAPE)
    if command not in (MTIME_SHAPE, pruned):
        raise ValueError("unsupported mtime pass shape")
    confined_find(command)
    with tempfile.TemporaryDirectory(prefix="mtime-pass-") as td:
        root = f"{td}/root"
        shadow = Path(root, "etc/shadow")
        shadow.parent.mkdir(parents=True)
        shadow.write_text(SAMPLE_SHADOW)
        Path(root, "home/yabanin").mkdir(parents=True)
        Path(root, "tmp").mkdir()
        for name in SEEDED:
            os.utime(Path(root, name), (epoch + 86400, epoch + 86400))
        scratch_path = Path(root, scratch)
        proc = subprocess.run(
            [interpreter, "-c", TRUSTED_REWRITE, "rewrite", str(shadow), str(scratch_path)],
            env={"PATH": path, "SOURCE_DATE_EPOCH": str(epoch)},
            capture_output=True, text=True, timeout=60, cwd=td,
        )
        if proc.returncode == 0:
            proc = run_trusted_find(root, epoch, path, command == pruned)
        mtimes = {
            name: int(os.lstat(Path(root, name)).st_mtime)
            for name in SEEDED + (scratch,)
            if os.path.lexists(Path(root, name))
        }
        return proc, mtimes


def replaced(text, old, new):
    """`text` with its one occurrence of `old` swapped for `new`."""
    if text.count(old) != 1:
        raise ValueError(f"expected exactly one {old!r}")
    return text.replace(old, new)


def run_guard(guard, epoch, interpreter, path):
    """Run the fixed guard only after an exact source-shape check."""
    if guard != GUARD_SHAPE:
        raise ValueError("unsupported epoch guard shape")
    env = {"PATH": path, "SOURCE_DATE_EPOCH": epoch}
    return subprocess.run(
        [interpreter, "-c", GUARD_SHAPE], env=env, capture_output=True, text=True, timeout=60,
    )


def busybox_shell(directory):
    """A PATH holding only the busybox applets the rewrite and the mtime
    pass need, or False when the host has no busybox."""
    busybox = shutil.which("busybox")
    if busybox is None:
        return False
    directory.mkdir()
    for applet in ("sh", "awk", "cat", "rm", "grep", "find", "touch"):
        (directory / applet).symlink_to(busybox)
    return True


def strip_non_code(line):
    """The line without text the shell does not execute.

    A comment is cut only where a `#` starts outside quotes, so a quoted
    "build #1" stays and the command after it is still seen. Quoted text
    without an expansion is removed next. A double-quoted "$(...)" or
    `...` substitution stays, since it runs a command; only its quotes go,
    so the "(" before the command is visible.
    """
    # The leading space gives a first `#` a character to follow.
    line = " " + line
    code = ""
    quote = ""
    index = 0
    while index < len(line):
        char = line[index]
        if char == "\\" and quote != "'":
            code += line[index:index + 2]
            index += 2
            continue
        if quote:
            quote = "" if char == quote else quote
        elif char in "'\"":
            quote = char
        elif char == "#" and not NOT_COMMENT.match(code[-1]):
            break
        code += char
        index += 1
    return QUOTED.sub(" ", code).replace('"', " ")


def starts_command(line, pattern):
    """True when `pattern` matches where a command starts on one script line."""
    if NESTED_CODE.search(line):
        # Its quotes delimit code, not prose, and that code may hold a `#`,
        # so nothing is stripped here but the quotes.
        line = line.replace("'", "").replace('"', "")
    else:
        line = strip_non_code(line)
    return bool(pattern.search(line))


def script_lines(step):
    """A step's own script as lines, without whole-line comments."""
    # A backslash-newline continues one command across two script lines.
    script = (step.get("run") or "").replace("\\\n", " ")
    return [line for line in script.splitlines() if not line.lstrip().startswith("#")]


def runs_cosign(step):
    """True when a step's own script starts a cosign subcommand.

    Not detected: cosign reached through a variable ("$TOOL" sign), a
    quoted command word ("cosign" sign) or an inner script. Doubt is
    reported, not excused: prose beside a nested `-c` shell, `eval` or an
    expansion is a false positive, never a miss.
    """
    return any(starts_command(line, COSIGN_COMMAND) for line in script_lines(step))


def runs_publish(step):
    """Recognize direct Docker pushes and build-push-action image exports."""
    if step.get("uses", "").lower().startswith("docker/build-push-action@"):
        inputs = {key.lower(): value for key, value in (step.get("with") or {}).items()}
        # Exporters can publish independently of the push shorthand.
        return "outputs" in inputs or str(inputs.get("push", False)).lower() != "false"
    return any(starts_command(line, PUBLISH_COMMAND) for line in script_lines(step))


class WrittenLoader(yaml.SafeLoader):
    """SafeLoader that keeps, for a `continue-on-error` key, the scalar
    nodes written for it instead of a constructed value.

    The constructed value cannot tell a literal `false` from the YAML 1.1
    words `no` and `off`, which PyYAML reads as False too, or from `0` and
    `null`, which only equal it. The nodes decide, and a key merged in is
    among them.
    """

    def construct_mapping(self, node, deep=False):
        mapping = super().construct_mapping(node, deep)
        if "continue-on-error" in mapping:
            mapping["continue-on-error"] = tuple(
                value for key, value in node.value if key.value == "continue-on-error"
            )
        return mapping

    def compose_scalar_node(self, anchor):
        event = self.peek_event()
        node = super().compose_scalar_node(anchor)
        node.explicit_tag = event.tag is not None
        return node


def literal_false(nodes):
    """True when `nodes`, what a step wrote for `continue-on-error`, is
    nothing or one plain `false`: a bool node spelled that way."""
    return len(nodes) <= 1 and all(
        isinstance(node, yaml.ScalarNode) and node.tag == BOOL_TAG
        and node.style is None and not getattr(node, "explicit_tag", False)
        and node.value.lower() == "false" for node in nodes
    )


def usable_installer(step):
    """True for a commit-SHA-pinned installer step that always runs and
    whose failure fails the job: no step-level `if`, and
    `continue-on-error` not written or written as one literal `false`.

    `true`, `null`, an empty value, `0`, the quoted "false" and the YAML
    1.1 words `no` and `off` do not count.
    """
    if not INSTALLER.match(step.get("uses") or ""):
        return False
    return "if" not in step and literal_false(step.get("continue-on-error", ()))


def unprotected_in(job, steps):
    """(job, step) for each registry push or cosign step among `steps`
    that a failed installer would not stop: it comes before the usable
    installer, or its own step-level `if` can run it after that failure."""
    unbound = []
    installed = False
    for step in steps:
        if usable_installer(step):
            installed = True
        elif runs_cosign(step) or runs_publish(step):
            if not installed or "if" in step:
                unbound.append((job, step.get("name")))
    return unbound


def unprotected_release_steps(workflow_text):
    """(job, step) for every registry push or cosign step that a failed
    installer does not stop, in jobs that run cosign."""
    unbound = []
    jobs = yaml.load(workflow_text, Loader=WrittenLoader)["jobs"]
    for job, definition in jobs.items():
        steps = definition.get("steps") or []
        if any(runs_cosign(step) for step in steps):
            unbound.extend(unprotected_in(job, steps))
    return unbound


class ShadowNormalizationControls(unittest.TestCase):
    # Floor-division boundaries (last and first second of a UTC day) plus the
    # values a release build and a zero epoch produce.
    EPOCHS = (0, 86399, 86400, 1764300000, 1764374399, 1764374400, 2000000000)
    # A plain decimal epoch is accepted; an empty, non-numeric or zero-padded
    # one is refused, because the shell reads a leading zero as octal.
    GUARD_CASES = (
        ("0", True), ("1764300000", True),
        ("", False), ("01", False), ("007", False), ("08", False), ("1x", False),
    )
    HEAD = None
    EPOCH = 1764300000

    @classmethod
    def setUpClass(cls):
        with (ROOT / DOCKERFILE).open(encoding="utf-8", newline="") as source:
            cls.HEAD = source.read()

    def setUp(self):
        self.rewrite = shadow_rewrite(self.HEAD)
        self.scratch = str(Path(SCRATCH.search(self.rewrite).group(1)).relative_to("/"))
        self.shells = [("sh", os.environ.get("PATH", ""))]
        busybox_dir = Path(tempfile.mkdtemp(prefix="busybox-")) / "bin"
        self.addCleanup(shutil.rmtree, busybox_dir.parent, ignore_errors=True)
        # Without busybox on the host the rewrite runs under the host shell
        # alone; test_busybox_leg_ran then reports the missing leg as a skip.
        if busybox_shell(busybox_dir):
            self.shells.append((str(busybox_dir / "sh"), str(busybox_dir)))

    def rewrite_sample(self, sample, epoch, shell):
        interpreter, path = shell
        with tempfile.TemporaryDirectory(prefix="shadow-sample-") as td:
            shadow = Path(td) / "shadow"
            shadow.write_text(sample)
            shadow.chmod(0o640)
            proc = run_rewrite(self.rewrite, shadow, epoch, interpreter, path)
            mode = stat.S_IMODE(shadow.stat().st_mode)
            return proc, shadow.read_text(), mode

    def expected_shadow(self, epoch):
        return ALPINE_SHADOW + f"yabanin:!:{epoch // 86400}:0:99999:7:::\n"

    def test_day_is_epoch_derived_and_every_other_byte_is_untouched(self):
        for shell in self.shells:
            for epoch in self.EPOCHS:
                with self.subTest(shell=shell[0], epoch=epoch):
                    proc, text, mode = self.rewrite_sample(SAMPLE_SHADOW, epoch, shell)
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                    fields = text.splitlines()[-1].split(":")
                    self.assertEqual(fields[1], "!", "account must stay locked")
                    self.assertEqual(fields[2], str(epoch // 86400))
                    self.assertEqual(text, self.expected_shadow(epoch))
                    # Alpine ships /etc/shadow as 0640 root:shadow; the in-place
                    # rewrite must not widen or narrow it.
                    self.assertEqual(mode, 0o640)

    def test_same_epoch_is_deterministic_and_epochs_differ_only_in_the_day(self):
        first, second = 1764300000, 1764374400
        for shell in self.shells:
            with self.subTest(shell=shell[0]):
                _, repeated_a, _ = self.rewrite_sample(SAMPLE_SHADOW, first, shell)
                _, repeated_b, _ = self.rewrite_sample(SAMPLE_SHADOW, first, shell)
                self.assertEqual(repeated_a, repeated_b)
                _, later, _ = self.rewrite_sample(SAMPLE_SHADOW, second, shell)
                self.assertEqual(repeated_a.splitlines()[:-1], later.splitlines()[:-1])
                before = repeated_a.splitlines()[-1].split(":")
                after = later.splitlines()[-1].split(":")
                self.assertEqual(
                    [i for i, pair in enumerate(zip(before, after)) if pair[0] != pair[1]],
                    [2],
                )

    def test_rewrite_refuses_to_write_an_unlocked_account_row(self):
        unlocked = ALPINE_SHADOW + f"yabanin::{BUILD_DAY}:0:99999:7:::\n"
        for shell in self.shells:
            with self.subTest(shell=shell[0]):
                proc, text, _ = self.rewrite_sample(unlocked, 1764300000, shell)
                self.assertNotEqual(proc.returncode, 0, "guard must fail closed")
                self.assertEqual(text, unlocked, "guard must fail before the rewrite")

    def mtime_outcome(self, command, shell):
        return run_mtime_pass(self.rewrite, command, self.scratch, self.EPOCH, *shell)

    def assert_repinned(self, outcome):
        """The pass ran clean, removed the scratch file and left every
        seeded mtime equal to the epoch."""
        proc, mtimes = outcome
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(mtimes, dict.fromkeys(SEEDED, self.EPOCH))

    def test_mtime_pass_repins_the_roots_and_the_changed_files(self):
        # Creating and removing the scratch file bumps /tmp to the wall
        # clock, and the rewrite bumps /etc/shadow, so the pass must reach
        # the roots as well as the file it changed.
        command = mtime_pass(self.HEAD)
        self.assertTrue(command.endswith('touch -h -d "@${SOURCE_DATE_EPOCH}" {} +'))
        self.assertEqual(confined_find(command), list(FIND_ROOTS))
        for shell in self.shells:
            with self.subTest(shell=shell[0]):
                self.assert_repinned(self.mtime_outcome(command, shell))

    def test_a_pass_that_prunes_every_root_is_refused(self):
        # `find /etc /home /tmp -prune -o -exec touch` touches nothing.
        command = mtime_pass(self.HEAD)
        pruned = re.sub(r"\\\([^)]*\\\)", "", command)
        self.assertNotEqual(pruned, command, "the pass excludes nothing by path")
        for shell in self.shells:
            with self.subTest(shell=shell[0]):
                outcome = self.mtime_outcome(pruned, shell)
                # The pass ran; it is its result that fails.
                self.assertEqual(outcome[0].returncode, 0, outcome[0].stderr)
                with self.assertRaises(AssertionError):
                    self.assert_repinned(outcome)

    def test_an_unconfined_mtime_pass_never_reaches_a_shell(self):
        # `/`, `..` and `~` are not below the disposable roots, and no
        # other start point is moved there. A shell operator, expansion or
        # redirect written into the expression would run outside `find`.
        # Either way the pass is refused before a shell starts, not after
        # it ran over the host.
        command = mtime_pass(self.HEAD)
        cases = {
            "the whole filesystem": command.replace(" /tmp", " /"),
            "the parent directory": command.replace(" /tmp", " .."),
            "the home directory": command.replace(" /tmp", " ~"),
            "a relative directory": command.replace(" /tmp", " home"),
            "above an allowed root": command.replace(" /tmp", " /tmp/.."),
            "another absolute directory": command.replace(" /tmp", " /var"),
            "a second action": command.replace("-prune -o", "-prune -o -delete -o"),
            "a symlink-following option": command.replace(" /tmp", " /tmp -L"),
            "the follow primary": command.replace("-prune -o", "-prune -follow -o"),
            "a parent path": command.replace("/etc/hosts", "/etc/../hosts"),
            "a command list": command.replace("-prune -o", "-prune ; true ; -o"),
            "a command on the next line": command.replace("-prune -o", "-prune -o\ntrue\n"),
            "a carriage return": command.replace("-prune -o", "-prune -o\rtrue\r"),
            "another command": f"true && {command}",
        }
        for label, mutant in cases.items():
            with self.subTest(case=label):
                self.assertNotEqual(mutant, command)
                shell = mock.patch.object(
                    subprocess, "run", side_effect=AssertionError("a shell started")
                )
                with shell as spawned, self.assertRaises(ValueError):
                    run_mtime_pass(self.rewrite, mutant, self.scratch, self.EPOCH, *self.shells[0])
                self.assertEqual(spawned.call_count, 0)

    def assert_refused(self, proc, epoch):
        """The guard stopped the build with exit status 1 and named the value."""
        self.assertEqual(proc.returncode, 1, f"guard answered {epoch!r} with {proc.returncode}")
        self.assertIn("FAIL: SOURCE_DATE_EPOCH", proc.stderr)
        self.assertIn(f"'{epoch}'", proc.stderr)

    def test_each_stage_guards_its_epoch_before_the_first_use(self):
        layout = stage_layout(self.HEAD)
        self.assertEqual(list(layout)[0], (0, "builder"))
        self.assertEqual(len(layout), 2, "builder and runtime stage each guard the epoch")
        self.assertEqual(guard_problems(self.HEAD), [])
        for stage, (guards, first_use) in layout.items():
            with self.subTest(stage=stage):
                self.assertEqual(len(guards), 1)
                self.assertIsNotNone(first_use, "a stage that never reads the epoch needs no guard")
                self.assertLess(guards[0][0], first_use)

    def test_full_line_comment_ending_in_backslash_does_not_swallow_next_from(self):
        dockerfile = (
            "FROM alpine AS builder\nARG SOURCE_DATE_EPOCH\n" + GUARD_RUN + "\n"
            "# this full-line comment ends with a continuation marker \\\n"
            "FROM alpine AS runtime\nARG SOURCE_DATE_EPOCH\n" + GUARD_RUN + "\n"
        )
        self.assertEqual(list(stage_layout(dockerfile)), [(0, "builder"), (1, "runtime")])
        self.assertEqual(guard_problems(dockerfile), [])

    def test_case_insensitive_run_guard_fixture(self):
        dockerfile = (
            "FROM alpine AS builder\nARG SOURCE_DATE_EPOCH\n"
            + "rUn " + GUARD_RUN[4:] + "\n"
        )
        self.assertEqual(len(stage_layout(dockerfile)), 1)
        self.assertEqual(guard_problems(dockerfile), [])

    def test_epoch_arg_is_declared_in_each_stage_before_its_guard(self):
        guard = GUARD_RUN + "\n"
        builder = "FROM alpine AS builder\nARG SOURCE_DATE_EPOCH\n" + guard
        cases = {
            "each stage": (builder + "FROM alpine AS runtime\naRg SOURCE_DATE_EPOCH=0\n" + guard, []),
            "global only": ("ARG SOURCE_DATE_EPOCH\nFROM alpine AS builder\n" + guard,
                            [((0, "builder"), "epoch ARG not declared before guard")]),
            "other stage": (builder + "FROM alpine AS runtime\n" + guard,
                            [((1, "runtime"), "epoch ARG not declared before guard")]),
            "late": ("FROM alpine AS builder\n" + guard + "ARG SOURCE_DATE_EPOCH\n",
                     [((0, "builder"), "epoch ARG not declared before guard")]),
            "different arg": ("FROM alpine AS builder\nARG SOURCE_DATE_EPOCH_OTHER\n" + guard,
                              [((0, "builder"), "epoch ARG not declared before guard")]),
        }
        for label, (text, expected) in cases.items():
            with self.subTest(case=label):
                self.assertEqual(guard_problems(text), expected)

    def test_removing_either_real_stage_epoch_arg_is_reported(self):
        lines = instructions(self.HEAD)
        declarations = [i for i, line in enumerate(lines) if line == "ARG SOURCE_DATE_EPOCH"]
        stages_by_order = list(stage_layout(self.HEAD))
        self.assertEqual(len(declarations), 2)
        for index, stage in zip(declarations, stages_by_order):
            with self.subTest(stage=stage):
                mutant = "\n".join(lines[:index] + lines[index + 1:])
                self.assertIn((stage, "epoch ARG not declared before guard"), guard_problems(mutant))

    def test_epoch_guards_refuse_empty_non_numeric_and_zero_padded_values(self):
        cases = product(stage_layout(self.HEAD).items(), self.shells, self.GUARD_CASES)
        for (stage, (guards, _)), (interpreter, path), (epoch, accepted) in cases:
            with self.subTest(stage=stage, shell=interpreter, epoch=epoch):
                proc = run_guard(guards[0][1], epoch, interpreter, path)
                if accepted:
                    self.assertEqual(proc.returncode, 0, proc.stderr)
                else:
                    # The builder must learn which value was refused.
                    self.assert_refused(proc, epoch)

    def test_exit_status_two_is_not_a_refusal(self):
        guard = stage_layout(self.HEAD)[(0, "builder")][0][0][1]
        other = guard.replace("exit 1", "exit 2")
        self.assertNotEqual(other, guard)
        for interpreter, path in self.shells:
            with self.subTest(shell=interpreter):
                with self.assertRaisesRegex(ValueError, "unsupported epoch guard"):
                    run_guard(other, "", interpreter, path)

    def test_unexpected_rewrite_and_guard_shapes_never_start_a_process(self):
        guard = stage_layout(self.HEAD)[(0, "builder")][0][0][1]
        with mock.patch.object(subprocess, "run") as spawned:
            with self.assertRaisesRegex(ValueError, "unsupported shadow rewrite"):
                run_rewrite(self.rewrite + " && true", Path("unused"), self.EPOCH, *self.shells[0])
            with self.assertRaisesRegex(ValueError, "unsupported epoch guard"):
                run_guard(guard + " ; true", "0", *self.shells[0])
            spawned.assert_not_called()

    def test_guard_problems_name_the_stage(self):
        lines = instructions(self.HEAD)
        builder, runtime = [i for i, line in enumerate(lines) if line.startswith(GUARD_RUN)]
        runtime_stage = list(stage_layout(self.HEAD))[1]
        guard = lines[runtime]
        without_runtime = lines[:runtime] + lines[runtime + 1:]
        late = (
            "FROM alpine AS builder\nARG SOURCE_DATE_EPOCH\n"
            "RUN touch -d @${SOURCE_DATE_EPOCH} /x\n" + guard + "\n"
            "FROM alpine AS runtime\nARG SOURCE_DATE_EPOCH\n" + guard + "\nRUN true\n"
        )
        cases = {
            "runtime guard missing": (
                "\n".join(without_runtime), [(runtime_stage, "0 guards")],
            ),
            "builder guard duplicated": (
                "\n".join(lines[:builder + 1] + [lines[builder]] + lines[builder + 1:]),
                [((0, "builder"), "2 guards")],
            ),
            "runtime guard moved into the builder": (
                "\n".join(without_runtime[:builder + 1] + [guard] + without_runtime[builder + 1:]),
                [((0, "builder"), "2 guards"), (runtime_stage, "0 guards")],
            ),
            "guard after the first use": (
                late, [((0, "builder"), "first use precedes the guard")],
            ),
        }
        for label, (mutated, expected) in cases.items():
            with self.subTest(case=label):
                self.assertEqual(guard_problems(mutated), expected)

    def test_an_unnamed_stage_on_the_runtime_base_is_its_own_stage(self):
        # The runtime stage is unnamed, so its label is its base image: a
        # second unnamed FROM on that image carries the same label. Each
        # FROM is its own stage, so the guard moved into the new, unused
        # one leaves the real runtime stage unguarded.
        lines = instructions(self.HEAD)
        starts = [i for i, line in enumerate(lines) if from_operands(line)]
        guards = [i for i, line in enumerate(lines) if is_epoch_guard(line)]
        base = from_operands(lines[starts[1]])[0]
        builder, runtime = list(stage_layout(self.HEAD))
        self.assertEqual(runtime, (1, base))
        mutant = (
            lines[:starts[1]] + [f"FROM {base}", "ARG SOURCE_DATE_EPOCH", lines[guards[1]]]
            + lines[starts[1]:guards[1]] + lines[guards[1] + 1:]
        )
        mutated = "\n".join(mutant)
        self.assertEqual(list(stage_layout(mutated)), [builder, (1, base), (2, base)])
        self.assertEqual(guard_problems(mutated), [((2, base), "0 guards")])

    def test_case_insensitive_from_stage_after_runtime_guard_is_unguarded(self):
        lines = instructions(self.HEAD)
        starts = [i for i, line in enumerate(lines) if from_operands(line)]
        runtime = starts[1]
        guards = [i for i, line in enumerate(lines) if is_epoch_guard(line)]
        base = from_operands(lines[runtime])[0]
        guard = guards[1]
        for keyword in ("from", "FrOm"):
            with self.subTest(keyword=keyword):
                mutant = lines[:guard + 1] + [
                    f"{keyword} {base}", "ARG SOURCE_DATE_EPOCH",
                    "ARG APK_MIRROR=https://dl-cdn.alpinelinux.org/alpine",
                ] + lines[guard + 1:]
                mutated = "\n".join(mutant)
                self.assertEqual(len(stage_layout(mutated)), 3)
                self.assertIn(((2, base), "0 guards"), guard_problems(mutated))

    def test_bom_prefixed_unguarded_from_is_rejected(self):
        mutant = (
            "\ufeffFROM golang:1.27.4-alpine@sha256:"
            "0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS unguarded\n"
            + self.HEAD
        )
        with self.assertRaisesRegex(ValueError, "UTF-8 BOM"):
            guard_problems(mutant)

    def test_account_run_rejects_commands_breaking_the_normalization_chain(self):
        cases = {
            "early exit before awk": ("&& awk -F:", "&& exit 0 && awk -F:"),
            "command break before awk": ("&& awk -F:", "; true; awk -F:"),
            "early exit before find": (
                "&& find /etc /home", "&& exit 0 && find /etc /home",
            ),
            "command break before find": (
                "&& find /etc /home", "; true; find /etc /home",
            ),
        }
        for label, (old, new) in cases.items():
            with self.subTest(case=label):
                mutant = replaced(self.HEAD, old, new)
                with self.assertRaisesRegex(ValueError, "unsupported command chain"):
                    shadow_rewrite(mutant)
                with self.assertRaisesRegex(ValueError, "unsupported command chain"):
                    mtime_pass(mutant)

    def test_escaped_terminal_backslash_cannot_hide_unguarded_stage(self):
        lines = instructions(self.HEAD)
        guard = [i for i, line in enumerate(lines) if is_epoch_guard(line)][1]
        mutant = lines[:guard + 1] + [
            "RUN echo " + "\\\\", "FROM alpine AS unguarded",
            "ARG SOURCE_DATE_EPOCH", "RUN echo $SOURCE_DATE_EPOCH",
        ] + lines[guard + 1:]
        with self.assertRaisesRegex(ValueError, "escaped terminal backslash"):
            guard_problems("\n".join(mutant))

    def test_spliced_from_without_space_exposes_unguarded_stage(self):
        lines = instructions(self.HEAD)
        guard = [i for i, line in enumerate(lines) if is_epoch_guard(line)][1]
        mutant = lines[:guard + 1] + [
            "FR\\\nOM alpine AS unguarded", "ARG SOURCE_DATE_EPOCH",
            "RUN echo $SOURCE_DATE_EPOCH",
        ] + lines[guard + 1:]
        self.assertIn(((2, "unguarded"), "0 guards"), guard_problems("\n".join(mutant)))

    def test_nonbreaking_space_after_backslash_does_not_continue_instruction(self):
        mutant = (
            self.HEAD + "\nRUN echo \\ \nFROM alpine AS unguarded\n"
            "ARG SOURCE_DATE_EPOCH\nRUN echo $SOURCE_DATE_EPOCH\n"
        )
        with self.assertRaisesRegex(ValueError, "unsupported Dockerfile character"):
            guard_problems(mutant)

    def test_unicode_separator_cannot_hide_unguarded_stage_in_real_dockerfile(self):
        mutant = (self.HEAD + "\nRUN echo x\u2028# ignored by Python \\\n"
                  "FROM alpine AS unguarded\nARG SOURCE_DATE_EPOCH\n"
                  "RUN echo $SOURCE_DATE_EPOCH\n")
        with self.assertRaisesRegex(ValueError, "unsupported Dockerfile character"):
            guard_problems(mutant)

    def test_nonbreaking_space_before_comment_cannot_hide_unguarded_stage(self):
        mutant = (self.HEAD + "\n\u00a0# comment \\\n"
                  "FROM alpine AS unguarded\nARG SOURCE_DATE_EPOCH\n"
                  "RUN echo $SOURCE_DATE_EPOCH\n")
        with self.assertRaisesRegex(ValueError, "unsupported Dockerfile character"):
            guard_problems(mutant)

    def test_physical_lines_allow_crlf_but_reject_other_separators(self):
        self.assertEqual(instructions("FROM alpine\r\nRUN true\r\n"),
                         ["FROM alpine", "RUN true"])
        for separator in ("\r", "\v", "\f", "\x1c", "\x85", "\u2029"):
            with self.subTest(separator=repr(separator)):
                with self.assertRaisesRegex(ValueError, "unsupported Dockerfile character"):
                    instructions("FROM alpine" + separator + "RUN true\n")

    def test_heredoc_literal_dockerfile_cannot_fool_stage_guard(self):
        mutant = (
            self.HEAD + "\nRUN <<EOF\nFROM alpine AS unguarded\n"
            "ARG SOURCE_DATE_EPOCH\n" + GUARD_RUN + "\nEOF\n"
        )
        with self.assertRaisesRegex(ValueError, "heredocs are unsupported"):
            guard_problems(mutant)

    def test_account_creation_without_shadow_rewrite_is_rejected(self):
        account = adduser_run(self.HEAD)
        without = replaced(account, self.rewrite, "")
        self.assertIn("adduser -S yabanin -G yabanin", without)
        self.assertIn("&& find /etc /home /tmp", without)
        with self.assertRaisesRegex(ValueError, "adduser RUN has an unsupported command chain"):
            shadow_rewrite(without)
        # Without a rewrite, adduser's own row is what the image ships: a
        # wall-clock day that no epoch derives.
        self.assertNotEqual(BUILD_DAY, 1764300000 // 86400)

    def test_busybox_leg_ran(self):
        # A host without busybox must not read as an all-green run.
        if len(self.shells) == 1:
            self.skipTest(
                "busybox is not on the host PATH: only the host shell was exercised"
            )


class CosignInstallerControls(unittest.TestCase):
    SHA = "a" * 40
    SIGN = "      - name: Sign\n        run: |\n          cosign sign --yes img@sha256:abc\n"
    # Scripts that start the cosign binary where a plain command list would
    # miss it, and scripts that only mention cosign.
    COMMANDS = (
        "/usr/local/bin/cosign sign --yes img\n",
        'digest="$(cosign manifest get img)"\n',
        'if ! cosign verify --key "$KEY" img; then exit 1; fi\n',
        "cosign \\\n  sign --yes img\n",
        "cosign --version\n",
        "sh -c 'cosign sign img'\n",
        'bash -c "cosign sign img"\n',
        "bash --rcfile /dev/null -c 'cosign sign img'\n",
        'sudo -u signer sh -c "cosign sign img"\n',
        "xargs -I{} sh -c 'cosign sign --yes {}'\n",
        "eval 'cosign sign img'\n",
        # A quoted `#` is not a comment; the command after it still runs.
        'echo "build #1 $IMAGE" && cosign sign img\n',
        'echo "say \\" # done" && cosign sign img\n',
    )
    MENTIONS = (
        "# cosign sign runs in the next step\n",
        "docker push img  # cosign attest follows\n",
        'echo "signing with owner cosign key-pair"\n',
        "echo 'run cosign sign after the push'\n",
        'echo "build #1" # cosign sign img\n',
        "command -v cosign || echo missing\n",
        "bash -euo pipefail -c 'docker push img'\n",
        "ssh -c aes128-ctr host  # cosign sign runs on the host\n",
    )

    @staticmethod
    def workflow(*steps):
        return "jobs:\n  job:\n    steps:\n" + "".join(steps)

    @staticmethod
    def step(script, *extra):
        """A step whose `run:` block is the given script and that carries
        the `extra` keys."""
        body = "".join(f"          {line}\n" for line in script.splitlines())
        keys = "".join(f"        {line}\n" for line in extra)
        return f"      - name: Check\n{keys}        run: |\n{body}"

    @staticmethod
    def installer(reference, *extra):
        """An installer step carrying the `extra` keys."""
        lines = "".join(f"        {line}\n" for line in extra)
        return (
            f"      - name: Install cosign\n{lines}"
            f"        uses: sigstore/cosign-installer@{reference}\n"
        )

    @staticmethod
    def installer_with(block, key, value):
        """The installer step `block` carrying `key: value`, in place of
        the key's own line when it has one: never two keys of that name,
        which a loader would silently fold into the last one."""
        line = f"        {key}: {value}\n"
        existing = re.compile(rf"        {re.escape(key)}:[^\n]*\n")
        if existing.search(block):
            return existing.sub(lambda _: line, block)
        return block.replace("        uses:", line + "        uses:")

    def test_every_publish_and_cosign_step_follows_a_pinned_installer(self):
        self.assertEqual(unprotected_release_steps((ROOT / WORKFLOW).read_text()), [])

    def test_installer_pin_matches_the_recorded_mapping(self):
        text = (ROOT / WORKFLOW).read_text()
        recorded = re.search(r"^#\s+sigstore/cosign-installer\s+\S+\s+->\s+([0-9a-f]{40})\s*$", text, re.M)
        used = set(re.findall(r"sigstore/cosign-installer@([0-9a-f]{40})", text))
        self.assertIsNotNone(recorded, "workflow no longer records the installer mapping")
        self.assertEqual(used, {recorded.group(1)})

    def test_detector_flags_unpinned_foreign_and_late_installs(self):
        pinned = self.installer(self.SHA)
        cases = {
            "pinned installer first": (self.workflow(pinned, self.SIGN), []),
            "installer after use": (self.workflow(self.SIGN, pinned), [("job", "Sign")]),
            "tag instead of commit": (self.workflow(self.installer("v3"), self.SIGN), [("job", "Sign")]),
            "installer in another job": (
                "jobs:\n  other:\n    steps:\n" + pinned + "  job:\n    steps:\n" + self.SIGN,
                [("job", "Sign")],
            ),
        }
        for label, (text, expected) in cases.items():
            with self.subTest(case=label):
                self.assertEqual(unprotected_release_steps(text), expected)

    def test_installer_that_may_not_run_or_fail_does_not_count(self):
        pinned = self.installer(self.SHA)
        publish = self.step("docker push img")
        cases = {
            "skipped installer": (
                self.workflow(self.installer(self.SHA, "if: ${{ false }}"), self.SIGN),
                [("job", "Sign")],
            ),
            "conditionally run installer": (
                self.workflow(self.installer(self.SHA, "if: github.event_name == 'push'"), self.SIGN),
                [("job", "Sign")],
            ),
            "failure-suppressed installer": (
                self.workflow(self.installer(self.SHA, "continue-on-error: true"), self.SIGN),
                [("job", "Sign")],
            ),
            "installer whose failure counts": (
                self.workflow(self.installer(self.SHA, "continue-on-error: false"), self.SIGN),
                [],
            ),
            "publish before the installer": (self.workflow(publish, pinned, self.SIGN), [("job", "Check")]),
            "push in a job that never signs": (self.workflow(publish), []),
        }
        for label, (text, expected) in cases.items():
            with self.subTest(case=label):
                self.assertEqual(unprotected_release_steps(text), expected)

    def test_docker_push_and_image_push_require_prior_installer(self):
        pinned = self.installer(self.SHA)
        for command in ("docker push image", "docker image push image"):
            with self.subTest(command=command):
                push = self.step(command)
                self.assertEqual(unprotected_release_steps(self.workflow(push, pinned, self.SIGN)),
                                 [("job", "Check")])
                self.assertEqual(unprotected_release_steps(self.workflow(pinned, push, self.SIGN)), [])
                conditional = self.step(command, "if: ${{ always() }}")
                self.assertEqual(unprotected_release_steps(self.workflow(pinned, conditional, self.SIGN)),
                                 [("job", "Check")])
        self.assertFalse(runs_publish({"run": 'echo "docker image push image"'}))
        self.assertFalse(runs_publish({"run": "# docker image push image"}))

    def test_build_push_action_requires_installer_when_it_can_publish(self):
        pinned = self.installer(self.SHA)
        action = ("      - name: Build image\n"
                  f"        uses: docker/build-push-action@{self.SHA}\n")
        reported = [("job", "Build image")]
        for inputs in ("push: true", "push: 'true'", "push: ${{ inputs.publish }}",
                       "outputs: type=registry", "push: false\n          outputs: type=image,push=true"):
            with self.subTest(inputs=inputs):
                step = action + f"        with:\n          {inputs}\n"
                self.assertEqual(unprotected_release_steps(self.workflow(step, pinned, self.SIGN)), reported)
                self.assertEqual(unprotected_release_steps(self.workflow(pinned, step, self.SIGN)), [])
                conditional = step + "        if: always()\n"
                self.assertEqual(unprotected_release_steps(self.workflow(pinned, conditional, self.SIGN)), reported)
        for settings in ("", "        with:\n          push: false\n          load: true\n",
                         "        with:\n          push: 'false'\n"):
            with self.subTest(settings=settings):
                self.assertEqual(unprotected_release_steps(self.workflow(action + settings, pinned, self.SIGN)), [])

    def test_installer_failure_counts_only_for_an_absent_or_literal_false_key(self):
        # PyYAML reads `no` and `off` as False and `0` and `null` as its
        # equals; the key's own node decides, and none of them counts.
        sign = [("job", "Sign")]
        cases = {
            "absent": ((), []),
            "literal false": (("continue-on-error: false",), []),
            "literal False": (("continue-on-error: False",), []),
            "true": (("continue-on-error: true",), sign),
            "null": (("continue-on-error: null",), sign),
            "empty": (("continue-on-error:",), sign),
            "zero": (("continue-on-error: 0",), sign),
            "off": (("continue-on-error: off",), sign),
            "no": (("continue-on-error: no",), sign),
            "quoted false": (('continue-on-error: "false"',), sign),
            "explicit bool tag": (("continue-on-error: !!bool false",), sign),
            "explicit bool tag quoted": (("continue-on-error: !!bool \"false\"",), sign),
            "literal false, then true": (
                ("continue-on-error: false", "continue-on-error: true"), sign,
            ),
        }
        for label, (extra, expected) in cases.items():
            with self.subTest(case=label):
                text = self.workflow(self.installer(self.SHA, *extra), self.SIGN)
                self.assertEqual(unprotected_release_steps(text), expected)

    def test_real_installer_rejects_tagged_or_quoted_false_scalars(self):
        text = (ROOT / WORKFLOW).read_text()
        block = re.search(r"      - name: Install cosign\n(?: {8}[^\n]*\n)*", text)
        self.assertIsNotNone(block, "workflow no longer installs cosign by that step")
        block = block.group(0)
        unsigned = [("promote", name) for name in (PUBLISH_STEP, SIGN_STEP, ATTEST_STEP)]
        cases = {
            "anchor before verbatim bool tag": (
                '        continue-on-error: &flag !!bool "false"\n', unsigned,
            ),
            "anchor before non-specific tag": (
                "        continue-on-error: &flag ! false\n", unsigned,
            ),
            "tag before anchor": (
                '        continue-on-error: !!bool &flag "false"\n', unsigned,
            ),
            "verbatim bool tag": (
                "        continue-on-error: &flag !<tag:yaml.org,2002:bool> false\n", unsigned,
            ),
            "alias to tagged scalar": (
                '        anchor: &flag !!bool "false"\n'
                "        continue-on-error: *flag\n",
                unsigned,
            ),
            "plain false": ("        continue-on-error: false\n", []),
            "anchored plain false": ("        continue-on-error: &flag false\n", []),
        }
        for label, (settings, expected) in cases.items():
            with self.subTest(case=label):
                variant = block.replace("        uses:", settings + "        uses:")
                mutated = replaced(text, block, variant)
                self.assertEqual(unprotected_release_steps(mutated), expected)

    def test_a_step_condition_cannot_run_a_release_step_past_a_failed_install(self):
        # After a failed installer the job has failed; `always()`,
        # `failure()` or any other step-level `if` still runs the step.
        reported = [("job", "Check")]
        cases = {
            "publish under always()": (self.step("docker push img", "if: ${{ always() }}"), reported),
            "sign under failure()": (self.step("cosign sign img", "if: failure()"), reported),
            "sign under a condition": (
                self.step("cosign sign img", "if: github.event_name == 'push'"), reported,
            ),
            "unrelated step under always()": (self.step("echo done", "if: ${{ always() }}"), []),
        }
        for label, (step, expected) in cases.items():
            with self.subTest(case=label):
                job = self.workflow(self.installer(self.SHA), step, self.SIGN)
                self.assertEqual(unprotected_release_steps(job), expected)

    def test_real_workflow_installer_must_run_before_publish_and_sign(self):
        text = (ROOT / WORKFLOW).read_text()
        block = re.search(r"      - name: Install cosign\n(?: {8}[^\n]*\n)*", text)
        self.assertIsNotNone(block, "workflow no longer installs cosign by that step")
        block = block.group(0)
        self.assertIn("        uses: sigstore/cosign-installer@", block)
        publish, sign = (f"      - name: {name}\n" for name in (PUBLISH_STEP, SIGN_STEP))
        unsigned = [("promote", name) for name in (PUBLISH_STEP, SIGN_STEP, ATTEST_STEP)]
        without = replaced(text, block, "")
        with self.subTest(case="installer removed"):
            self.assertEqual(unprotected_release_steps(without), unsigned)
        # The key absent and the key as one literal false both count.
        forms = {
            "absent": block,
            "literal false": self.installer_with(block, "continue-on-error", "false"),
        }
        for form, base in forms.items():
            cases = {
                "skipped installer": (
                    replaced(text, block, self.installer_with(base, "if", "${{ false }}")), unsigned,
                ),
                "failure-suppressed installer": (
                    replaced(text, block, self.installer_with(base, "continue-on-error", "true")),
                    unsigned,
                ),
                "installer whose failure counts": (
                    replaced(text, block, self.installer_with(base, "continue-on-error", "false")), [],
                ),
                "installer between publish and sign": (
                    replaced(without, sign, base + sign), [("promote", PUBLISH_STEP)],
                ),
                "publish under always()": (
                    replaced(text, publish, publish + "        if: ${{ always() }}\n"),
                    [("promote", PUBLISH_STEP)],
                ),
                "sign under failure()": (
                    replaced(text, sign, sign + "        if: failure()\n"), [("promote", SIGN_STEP)],
                ),
            }
            for label, (mutated, expected) in cases.items():
                with self.subTest(form=form, case=label):
                    self.assertEqual(unprotected_release_steps(mutated), expected)

    def test_detector_flags_cosign_in_every_command_position(self):
        for script in self.COMMANDS:
            with self.subTest(script=script):
                self.assertEqual(
                    unprotected_release_steps(self.workflow(self.step(script))),
                    [("job", "Check")],
                )

    def test_cosign_words_outside_a_command_are_not_reported(self):
        for script in self.MENTIONS:
            with self.subTest(script=script):
                self.assertEqual(unprotected_release_steps(self.workflow(self.step(script))), [])


if __name__ == "__main__":
    unittest.main()
