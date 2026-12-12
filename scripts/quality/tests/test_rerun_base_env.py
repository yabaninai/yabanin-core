"""Regression: --rerun-failed binds re-executed gates to the prior base.

Oracles: a boundary make shim records each child's QUALITY_BASE verbatim;
real GNU make proves command-line assignments beat conflicting MAKEFLAGS;
forged manifests prove the verifier rejects base substitution, unanchored
reruns and HEAD claims over non-HEAD parents."""

import hashlib
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

SCRIPTS_QUALITY = Path(__file__).resolve().parents[1]
if str(SCRIPTS_QUALITY) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_QUALITY))

import quality  # noqa: E402

AMBIENT_DRIFT = "ambient-drift-not-a-commit"
GATES = ["critical-go", "python-sdk", "docs"]

FAKE_MAKE = """#!/bin/sh
# Gate boundary shim: records "$2|$QUALITY_BASE" verbatim, exits 0 for docs
# (seeded carry) or $FAKE_MAKE_EXIT otherwise. Never a real build tool.
printf '%s\\n' "$2|$QUALITY_BASE" >> "$FAKE_MAKE_CAPTURE"
case "$2" in
  *_quality-docs) exit 0 ;;
  *) exit "${FAKE_MAKE_EXIT:-0}" ;;
esac
"""

_MISSING = object()
_UNSET = object()
_FORGE_BASE = "c" * 40
_OTHER_BASE = "d" * 40


def fake_base_commit(root, base, head_commit=None):
    """Deterministic stand-in for base_commit: forge dirs are not git repos."""
    if not isinstance(base, str):
        return None
    if base == "HEAD":
        return head_commit
    return {_FORGE_BASE: _FORGE_BASE, _OTHER_BASE: _OTHER_BASE}.get(base.strip())


def git(root, *args):
    proc = subprocess.run(["git", "-C", str(root), *args], check=True,
                          capture_output=True, text=True)
    return proc.stdout.strip()


def build_fixture(tmp):
    """Repo where base B adds base.txt and a later commit adds later.txt, so
    the B..HEAD scope is non-empty and a HEAD substitution collapses it."""
    root = tmp / "repo"
    root.mkdir()
    git(root, "init", "-q")
    git(root, "config", "user.name", "Fixture Runner")
    git(root, "config", "user.email", "fixture@example.invalid")
    (root / ".gitignore").write_text("artifacts/\n")
    (root / "base.txt").write_text("recorded task scope\n")
    git(root, "add", "-A")
    git(root, "commit", "-q", "-m", "base")
    base = git(root, "rev-parse", "HEAD")
    (root / "later.txt").write_text("committed after the task base\n")
    git(root, "add", "-A")
    git(root, "commit", "-q", "-m", "later")
    return root, base


CONFLICTING_MAKEFLAGS = " -- QUALITY_BASE=HEAD"


def requires_make(test):
    if not shutil.which("make"):
        test.skipTest("GNU make not available")


def make_fixture(tmp):
    """build_fixture plus a committed Makefile whose gate recipes print the
    QUALITY_BASE make actually consumed."""
    root, base = build_fixture(tmp)
    (root / "Makefile").write_text(
        "_quality-critical-go _quality-python-sdk:\n"
        "\t@printf 'recipe-base=%s\\n' '$(QUALITY_BASE)'\n")
    git(root, "add", "-A")
    git(root, "commit", "-q", "-m", "makefile")
    return root, base


def boundary(tmp, gate_exit):
    """Fake make on PATH plus an ambient QUALITY_BASE drift sentinel."""
    bindir = tmp / "bin"
    bindir.mkdir(exist_ok=True)
    make = bindir / "make"
    make.write_text(FAKE_MAKE)
    make.chmod(0o755)
    capture = tmp / "make-capture.txt"
    env = dict(os.environ)
    env["PATH"] = f"{bindir}{os.pathsep}{env.get('PATH', '')}"
    env["FAKE_MAKE_CAPTURE"] = str(capture)
    env["FAKE_MAKE_EXIT"] = str(gate_exit)
    env["QUALITY_BASE"] = AMBIENT_DRIFT
    return capture, env


def captured_lines(capture):
    if not capture.exists():
        return []
    return [line for line in capture.read_text().splitlines() if line]


def targets(lines):
    return sorted(line.split("|", 1)[0] for line in lines)


def bases(lines):
    return {line.split("|", 1)[1] for line in lines}


def run_dirs(root):
    return set((root / "artifacts" / "quality").iterdir())


def new_run_dir(root, before):
    """The run directory created after `before` was snapshotted; name order
    is ambiguous when seed and rerun share a timestamp second."""
    created = run_dirs(root) - before
    assert len(created) == 1, f"expected exactly one new run dir, got {created}"
    return created.pop()


def newest_run(root):
    return sorted(run_dirs(root))[-1]


def read_manifest(directory):
    return json.loads((directory / "manifest.json").read_text())


def verify(root, manifest_path, required=("critical-go",)):
    with redirect_stdout(io.StringIO()):
        return quality.verify_evidence(root, manifest_path, list(required))


class RerunBaseBindingTests(unittest.TestCase):
    """End-to-end: rerun children receive the recorded base via QUALITY_BASE,
    manifests anchor it, evidence verifies, tampering fails verification."""

    def scenario(self, jobs, head_mode):
        """head_mode seeds a base-less run: run() records the literal "HEAD"
        marker, so rerun children must get the pinned HEAD commit, not B."""
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-scenario-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        root, base = build_fixture(tmp)
        seeded_base = None if head_mode else base
        capture, env = boundary(tmp, gate_exit=1)
        with mock.patch.dict(os.environ, env), redirect_stdout(io.StringIO()):
            code = quality.run(root, GATES, ["changed"], 60, seeded_base, {},
                               jobs=jobs)
        self.assertEqual(code, 1, "seeded prior run must fail; unmasked exit")
        prior_dir = newest_run(root)
        self.assertEqual(read_manifest(prior_dir)["status"], "failed")
        expected_prior_base = "HEAD" if head_mode else base
        self.assertEqual(read_manifest(prior_dir)["base"], expected_prior_base)
        # Reference boundary: fresh runs keep inheriting the ambient value.
        self.assertEqual(bases(captured_lines(capture)), {AMBIENT_DRIFT})
        capture.unlink()
        dirs_before_rerun = run_dirs(root)
        _, rerun_env = boundary(tmp, gate_exit=0)
        with mock.patch.dict(os.environ, rerun_env), redirect_stdout(io.StringIO()):
            code = quality.rerun(root, prior_dir / "manifest.json", 60, jobs=jobs)
            self.assertEqual(os.environ.get("QUALITY_BASE"), AMBIENT_DRIFT,
                             "no process-global env mutation during rerun")
        self.assertEqual(code, 0, "rerun must pass; unmasked exit code")
        rerun_dir = new_run_dir(root, dirs_before_rerun)
        manifest = read_manifest(rerun_dir)
        lines = captured_lines(capture)
        expected_base = git(root, "rev-parse", "HEAD") if head_mode else base
        self.assertEqual(targets(lines),
                         ["_quality-critical-go", "_quality-python-sdk"])
        self.assertEqual(bases(lines), {expected_base},
                         "children must see the recorded base, never HEAD "
                         "fallback or ambient drift")
        by_name = {gate["name"]: gate for gate in manifest["gates"]}
        for name in ("critical-go", "python-sdk"):
            self.assertEqual(by_name[name]["status"], "passed")
            self.assertEqual(by_name[name]["exit_code"], 0)
            self.assertEqual(by_name[name]["quality_base"], expected_base)
        self.assertEqual(by_name["docs"]["log_source"], "prior")
        self.assertNotIn("quality_base", by_name["docs"])
        self.assertEqual(manifest["rerun_gates"],
                         ["critical-go", "python-sdk"])
        self.assertEqual(manifest["base"], expected_prior_base)
        self.assertTrue(verify(root, rerun_dir / "manifest.json"),
                        "bound rerun evidence must verify end-to-end")
        if not head_mode:
            # Command consistency end-to-end: dropping the assignment from
            # the recorded command fails verification despite the correct
            # quality_base anchor still being present.
            original = read_manifest(rerun_dir)
            no_cmd = json.loads(json.dumps(original))
            for gate in no_cmd["gates"]:
                gate["command"] = [arg for arg in gate["command"]
                                   if not arg.startswith("QUALITY_BASE=")]
            (rerun_dir / "manifest.json").write_text(json.dumps(no_cmd))
            self.assertFalse(
                verify(root, rerun_dir / "manifest.json"),
                "correct anchor without the command assignment must fail "
                "verification")
            # Anchor control: back to the manifest that already verified,
            # commands byte-identical, quality_base removed from exactly one
            # re-executed gate — the missing anchor is the sole difference
            # from accepted evidence.
            stripped = json.loads(json.dumps(original))
            next(gate for gate in stripped["gates"]
                 if gate["name"] == "critical-go").pop("quality_base")
            (rerun_dir / "manifest.json").write_text(json.dumps(stripped))
            self.assertFalse(
                verify(root, rerun_dir / "manifest.json"),
                "unanchored non-HEAD pass must fail verification: the exact "
                "invalid-evidence shape that shipped as a critical PASS")
        return root, base

    def test_sequential_rerun_binds_recorded_base(self):
        self.scenario(jobs=1, head_mode=False)

    def test_parallel_rerun_binds_recorded_base(self):
        self.scenario(jobs=3, head_mode=False)

    def test_head_scoped_rerun_keeps_head_semantics(self):
        self.scenario(jobs=1, head_mode=True)

    def test_head_scoped_rerun_parallel(self):
        self.scenario(jobs=3, head_mode=True)

    def test_fresh_run_reference_semantics_keep_ambient_env(self):
        """Control: without rerun, fresh-run children inherit the ambient
        environment unchanged (no QUALITY_BASE injection, no mutation)."""
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-fresh-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        root, base = build_fixture(tmp)
        capture, env = boundary(tmp, gate_exit=0)
        with mock.patch.dict(os.environ, env), redirect_stdout(io.StringIO()):
            code = quality.run(root, GATES, ["changed"], 60, base, {}, jobs=1)
            self.assertEqual(os.environ.get("QUALITY_BASE"), AMBIENT_DRIFT)
        self.assertEqual(code, 0)
        lines = captured_lines(capture)
        self.assertEqual(targets(lines), sorted(
            f"_quality-{name}" for name in GATES))
        self.assertEqual(bases(lines), {AMBIENT_DRIFT})


class MakeflagsPrecedenceTests(unittest.TestCase):
    """Real GNU make: re-executed gates must carry the resolved base on the
    command line, because a conflicting ambient MAKEFLAGS definition would
    otherwise override the process environment (and the recorded base)."""

    def assert_command_line_scope(self, profile, scope):
        requires_make(self)
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-makeflags-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        root, base = make_fixture(tmp)
        capture, env = boundary(tmp, gate_exit=1)
        with mock.patch.dict(os.environ, env), redirect_stdout(io.StringIO()):
            self.assertEqual(quality.run(root, GATES, [profile], 60, base,
                                         {}, jobs=1), 1)
        prior_manifest = newest_run(root) / "manifest.json"
        if capture.exists():
            capture.unlink()
        dirs_before_rerun = run_dirs(root)
        # No shim on PATH: the rerun invokes real make under a maximally
        # conflicting ambient definition.
        rerun_env = dict(os.environ)
        rerun_env["MAKEFLAGS"] = CONFLICTING_MAKEFLAGS
        rerun_env["QUALITY_BASE"] = AMBIENT_DRIFT
        sentinel = rerun_env["MAKEFLAGS"]
        with mock.patch.dict(os.environ, rerun_env), \
                redirect_stdout(io.StringIO()):
            code = quality.rerun(root, prior_manifest, 60, jobs=1)
            self.assertEqual(os.environ.get("MAKEFLAGS"), sentinel,
                             "no process-global MAKEFLAGS mutation")
        self.assertEqual(code, 0)
        rerun_dir = new_run_dir(root, dirs_before_rerun)
        manifest = read_manifest(rerun_dir)
        by_name = {gate["name"]: gate for gate in manifest["gates"]}
        for name in ("critical-go", "python-sdk"):
            gate = by_name[name]
            scope_args = [f"CRITICAL_GO_SCOPE={scope}"] if name == "critical-go" else []
            self.assertEqual(gate["command"],
                             ["make", "--no-print-directory",
                              f"_quality-{name}", *scope_args, f"QUALITY_BASE={base}"],
                             "command line must pin the resolved base")
            log_text = (rerun_dir / gate["log"]).read_text()
            self.assertIn(f"recipe-base={base}", log_text,
                          "recipe must consume the resolved base")
            self.assertNotIn("recipe-base=HEAD", log_text,
                             "MAKEFLAGS must not override the assignment")
            self.assertEqual(gate["quality_base"], base)
        self.assertEqual(by_name["docs"]["log_source"], "prior")
        self.assertTrue(verify(root, rerun_dir / "manifest.json"))

    def test_command_line_assignment_beats_conflicting_makeflags(self):
        self.assert_command_line_scope("changed", "changed")

    def test_full_rerun_preserves_critical_scope(self):
        self.assert_command_line_scope("full", "full")


class FailClosedBaseValidationTests(unittest.TestCase):
    """Malformed priors must raise before any gate executes."""

    def failed_prior(self, tmp):
        root, base = build_fixture(tmp)
        capture, env = boundary(tmp, gate_exit=1)
        with mock.patch.dict(os.environ, env), redirect_stdout(io.StringIO()):
            code = quality.run(root, GATES, ["changed"], 60, base, {}, jobs=1)
        self.assertEqual(code, 1)
        prior_manifest = newest_run(root) / "manifest.json"
        if capture.exists():
            capture.unlink()
        return root, base, capture, prior_manifest

    def tamper_base(self, prior_manifest, value=_MISSING, schema=_MISSING):
        doc = read_manifest(prior_manifest.parent)
        if value is _MISSING:
            doc.pop("base", None)
        else:
            doc["base"] = value
        if schema is not _MISSING:
            doc["schema_version"] = schema
        prior_manifest.write_text(json.dumps(doc))
        return doc

    def assert_fails_closed(self, root, capture, prior_manifest, pattern):
        runs_before = len(list((root / "artifacts" / "quality").iterdir()))
        with redirect_stdout(io.StringIO()):
            with self.assertRaisesRegex(ValueError, pattern):
                quality.rerun(root, prior_manifest, 60, jobs=1)
        self.assertFalse(capture.exists(), "no gate may execute")
        self.assertEqual(
            len(list((root / "artifacts" / "quality").iterdir())), runs_before,
            "no new run directory may be created")

    def test_v2_prior_without_base_fails_closed(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-nobase-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        root, base, capture, prior_manifest = self.failed_prior(tmp)
        self.tamper_base(prior_manifest)
        self.assert_fails_closed(root, capture, prior_manifest, "records no base")

    def test_v2_prior_with_malformed_base_fails_closed(self):
        for value, label in ((7, "integer"), ("", "empty string"),
                             ({"sha": "x"}, "dict")):
            with self.subTest(base=label):
                tmp = Path(tempfile.mkdtemp(prefix="rerun-base-malformed-"))
                self.addCleanup(lambda t=tmp: subprocess.run(
                    ["rm", "-rf", str(t)], check=False))
                root, base, capture, prior_manifest = self.failed_prior(tmp)
                self.tamper_base(prior_manifest, value=value)
                self.assert_fails_closed(root, capture, prior_manifest,
                                         "malformed base")

    def test_unresolvable_base_fails_closed(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-unresolvable-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        root, base, capture, prior_manifest = self.failed_prior(tmp)
        self.tamper_base(prior_manifest, value="0000000000000000000000000000000000000000")
        self.assert_fails_closed(root, capture, prior_manifest,
                                 "does not resolve to a commit")

    def test_legacy_v1_prior_without_base_keeps_head_semantics(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-legacy-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        root, base, capture, prior_manifest = self.failed_prior(tmp)
        self.tamper_base(prior_manifest, schema=1)
        dirs_before_rerun = run_dirs(root)
        _, rerun_env = boundary(tmp, gate_exit=0)
        with mock.patch.dict(os.environ, rerun_env), redirect_stdout(io.StringIO()):
            code = quality.rerun(root, prior_manifest, 60, jobs=1)
        self.assertEqual(code, 0)
        head = git(root, "rev-parse", "HEAD")
        lines = captured_lines(capture)
        self.assertEqual(bases(lines), {head})
        manifest = read_manifest(new_run_dir(root, dirs_before_rerun))
        self.assertEqual(manifest["base"], "HEAD")
        by_name = {gate["name"]: gate for gate in manifest["gates"]}
        self.assertEqual(by_name["critical-go"]["quality_base"], head)


_SNAPSHOT = {"commit": "a" * 40, "source_sha256": "b" * 64, "dirty": False}


def forge_rerun_manifest(tmp, base, anchor, status="passed", rerun=True,
                         parent_base=_UNSET, parent_schema=_UNSET,
                         current_base=_UNSET, current_schema=_UNSET,
                         command=_UNSET):
    """Old failed link + new rerun/fresh link claiming `base`, with real log
    bytes; anchor is the quality_base value stamped on the gate record.

    Base/schema/command knobs use two sentinels: _UNSET inherits `base` (or
    the schema default / the exact make command), _MISSING omits the key
    entirely (v1 legacy, broken v2, absent command). Explicit values tamper
    with the recorded field."""
    old_dir = tmp / "old-run"
    new_dir = tmp / "new-run"
    old_dir.mkdir()
    new_dir.mkdir()
    log = new_dir / "critical-go.log"
    log.write_bytes(b"gate output\n")
    gate = {"name": "critical-go", "status": status, "exit_code": 0,
            "log": "critical-go.log",
            "log_sha256": hashlib.sha256(log.read_bytes()).hexdigest()}
    if anchor is not _MISSING:
        gate["quality_base"] = anchor
    if command is _UNSET:
        gate["command"] = ["make", "--no-print-directory",
                           "_quality-critical-go", f"QUALITY_BASE={base}"]
    elif command is not _MISSING:
        gate["command"] = command
    if status == "skipped":
        gate["exit_code"] = 77
        gate["skip_reason"] = "not_applicable: nothing selected"
    new_report = {"schema_version": 2 if current_schema is _UNSET
                  else current_schema,
                  "evidence": {"registry": None},
                  "profiles": ["changed"], "status": "passed",
                  "source": dict(_SNAPSHOT), "source_after": dict(_SNAPSHOT),
                  "base": base,
                  "gates": [gate]}
    if current_base is not _UNSET:
        if current_base is _MISSING:
            new_report.pop("base")
        else:
            new_report["base"] = current_base
    if rerun:
        new_report["rerun_of"] = "old-run"
        new_report["rerun_of_manifest"] = str((old_dir / "manifest.json").resolve())
    parent_report = {"schema_version": 2 if parent_schema is _UNSET
                     else parent_schema,
                     "evidence": {"registry": None},
                     "profiles": ["changed"], "status": "failed",
                     "source": dict(_SNAPSHOT), "source_after": dict(_SNAPSHOT),
                     "gates": [{"name": "critical-go", "status": "failed",
                                "exit_code": 1, "log": "critical-go.log"}]}
    if parent_base is not _MISSING:
        parent_report["base"] = base if parent_base is _UNSET else parent_base
    (old_dir / "manifest.json").write_text(json.dumps(parent_report))
    (new_dir / "manifest.json").write_text(json.dumps(new_report))
    return new_dir / "manifest.json"


class ForgeVerificationMixin:
    """Shared oracle: forge a two-link manifest and verify it against the
    mocked snapshot/base_commit stand-ins (forge dirs are not git repos)."""

    def verify_forge(self, tmp, **kwargs):
        manifest = forge_rerun_manifest(tmp, **kwargs)
        with mock.patch.object(quality, "snapshot", return_value=dict(_SNAPSHOT)), \
                mock.patch.object(quality, "base_commit", fake_base_commit,
                                  create=True):
            return verify(tmp, manifest)


class RerunEvidenceSafeguardTests(ForgeVerificationMixin, unittest.TestCase):
    """verify_evidence: pass/skip claims of non-HEAD rerun links require the
    matching quality_base anchor; everything else stays accepted."""

    def test_anchored_non_head_pass_verifies(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-anchored-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertTrue(self.verify_forge(
            tmp, base=_FORGE_BASE, anchor=_FORGE_BASE))

    def test_unanchored_non_head_pass_is_rejected(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-unanchored-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertFalse(self.verify_forge(
            tmp, base=_FORGE_BASE, anchor=_MISSING))

    def test_wrong_anchor_is_rejected(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-wrong-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertFalse(self.verify_forge(
            tmp, base=_FORGE_BASE, anchor=_SNAPSHOT["commit"]))

    def test_head_base_pass_without_anchor_still_verifies(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-headpass-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertTrue(self.verify_forge(
            tmp, base="HEAD", anchor=_MISSING))

    def test_fresh_run_pass_without_anchor_still_verifies(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-freshforge-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertTrue(self.verify_forge(
            tmp, base=_FORGE_BASE, anchor=_MISSING, rerun=False))

    def test_unanchored_non_head_skip_is_rejected(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-unskip-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertFalse(self.verify_forge(
            tmp, base=_FORGE_BASE, anchor=_MISSING, status="skipped"))

    def test_anchored_non_head_skip_verifies(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-anchskip-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertTrue(self.verify_forge(
            tmp, base=_FORGE_BASE, anchor=_FORGE_BASE, status="skipped"))

    def test_head_base_skip_without_anchor_still_verifies(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-headskip-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        self.assertTrue(self.verify_forge(
            tmp, base="HEAD", anchor=_MISSING, status="skipped"))


class RerunBaseContinuityTests(unittest.TestCase):
    """verify_evidence: a rerun link must measure the same resolved base as
    the link it extends, checked before any HEAD exemption; genuine HEAD
    chains, legacy v1 priors and legitimate skips stay accepted."""

    def _verify(self, base=_UNSET, anchor=_MISSING, status="passed",
                parent_base=_UNSET, parent_schema=_UNSET,
                current_base=_UNSET, current_schema=_UNSET):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-continuity-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        manifest = forge_rerun_manifest(
            tmp, base=_FORGE_BASE if base is _UNSET else base, anchor=anchor,
            status=status, parent_base=parent_base,
            parent_schema=parent_schema, current_base=current_base,
            current_schema=current_schema)
        with mock.patch.object(quality, "snapshot",
                               return_value=dict(_SNAPSHOT)), \
                mock.patch.object(quality, "base_commit", fake_base_commit,
                                  create=True):
            return verify(tmp, manifest)

    def test_head_claim_over_non_head_parent_rejected(self):
        self.assertFalse(self._verify(
            base=_FORGE_BASE, parent_base=_FORGE_BASE, current_base="HEAD"),
            "a rerun over a non-HEAD parent may not claim HEAD")

    def test_missing_current_base_over_non_head_parent_rejected(self):
        self.assertFalse(self._verify(
            base=_FORGE_BASE, parent_base=_FORGE_BASE, current_base=_MISSING),
            "v2 rerun without any base over a non-HEAD parent fails closed")

    def test_mismatched_base_rejected(self):
        self.assertFalse(self._verify(
            base=_OTHER_BASE, anchor=_OTHER_BASE, parent_base=_FORGE_BASE),
            "a rerun may not switch scope relative to its parent link")

    def test_unresolvable_current_base_rejected(self):
        self.assertFalse(self._verify(
            base="dead", parent_base=_FORGE_BASE),
            "an unresolvable rerun base fails closed")

    def test_genuine_head_chain_verifies(self):
        self.assertTrue(self._verify(
            base="HEAD", parent_base="HEAD"))

    def test_anchored_skip_over_non_head_parent_verifies(self):
        self.assertTrue(self._verify(
            base=_FORGE_BASE, anchor=_FORGE_BASE, status="skipped"))

    def test_legacy_v1_parent_without_base_verifies(self):
        self.assertTrue(self._verify(
            base="HEAD", parent_base=_MISSING, parent_schema=1),
            "legacy v1 priors without a base keep HEAD semantics")

    def test_missing_v2_parent_base_rejected(self):
        self.assertFalse(self._verify(
            base="HEAD", parent_base=_MISSING),
            "a v2 parent without a base fails closed")


class CommandConsistencyTests(ForgeVerificationMixin, unittest.TestCase):
    """verify_evidence: a correct quality_base anchor does not rescue
    evidence whose recorded make command lacks, conflicts with or
    duplicates the QUALITY_BASE assignment; the exact command and genuine
    HEAD/fresh records stay accepted."""

    def forge_tmp(self):
        tmp = Path(tempfile.mkdtemp(prefix="rerun-base-cmd-"))
        self.addCleanup(lambda: subprocess.run(
            ["rm", "-rf", str(tmp)], check=False))
        return tmp

    def test_exact_command_with_matching_assignment_verifies(self):
        self.assertTrue(self.verify_forge(
            self.forge_tmp(), base=_FORGE_BASE, anchor=_FORGE_BASE,
            command=["make", "--no-print-directory", "_quality-critical-go",
                     f"QUALITY_BASE={_FORGE_BASE}"]))

    def test_missing_command_rejected_despite_correct_anchor(self):
        self.assertFalse(self.verify_forge(
            self.forge_tmp(), base=_FORGE_BASE, anchor=_FORGE_BASE,
            command=_MISSING),
            "correct anchor without a recorded command fails closed")

    def test_conflicting_assignment_rejected_despite_correct_anchor(self):
        self.assertFalse(self.verify_forge(
            self.forge_tmp(), base=_FORGE_BASE, anchor=_FORGE_BASE,
            command=["make", "--no-print-directory", "_quality-critical-go",
                     f"QUALITY_BASE={_OTHER_BASE}"]),
            "conflicting command assignment fails despite correct anchor")

    def test_duplicate_assignment_rejected(self):
        self.assertFalse(self.verify_forge(
            self.forge_tmp(), base=_FORGE_BASE, anchor=_FORGE_BASE,
            command=["make", "--no-print-directory", "_quality-critical-go",
                     f"QUALITY_BASE={_FORGE_BASE}",
                     f"QUALITY_BASE={_FORGE_BASE}"]),
            "duplicated assignments fail even when both match")

    def test_non_list_command_rejected(self):
        self.assertFalse(self.verify_forge(
            self.forge_tmp(), base=_FORGE_BASE, anchor=_FORGE_BASE,
            command=f"make --no-print-directory _quality-critical-go "
                    f"QUALITY_BASE={_FORGE_BASE}"),
            "command must be the argv list, not a flattened string")

    def test_head_link_without_command_still_verifies(self):
        self.assertTrue(self.verify_forge(
            self.forge_tmp(), base="HEAD", anchor=_MISSING, command=_MISSING),
            "genuine HEAD records stay unconstrained")

    def test_fresh_link_without_command_still_verifies(self):
        self.assertTrue(self.verify_forge(
            self.forge_tmp(), base=_FORGE_BASE, anchor=_MISSING,
            rerun=False, command=_MISSING),
            "fresh records stay unconstrained")


class DifferentialEvidenceTests(unittest.TestCase):
    """verify_evidence: a changed-scope requirement needs a critical-go
    record that compared the tree with the required base; a full-scope audit
    performs no lost-baseline-coverage comparison and cannot stand in."""

    def verify_scope(self, command, required=("critical-go",), critical_base=_UNSET):
        tmp = Path(tempfile.mkdtemp(prefix="differential-evidence-"))
        self.addCleanup(lambda: subprocess.run(["rm", "-rf", str(tmp)], check=True))
        manifest = forge_rerun_manifest(tmp, "HEAD", _MISSING, rerun=False, command=command)
        with mock.patch.object(quality, "snapshot", return_value=dict(_SNAPSHOT)):
            if critical_base is _UNSET:
                return quality.verify_evidence(tmp, manifest, list(required))
            return quality.verify_evidence(tmp, manifest, list(required), critical_base)

    AUDIT = ["make", "--no-print-directory", "_quality-critical-go", "CRITICAL_GO_SCOPE=full"]

    def differential(self, base):
        return self.AUDIT[:-1] + ["CRITICAL_GO_SCOPE=changed", "QUALITY_BASE=" + base]

    def test_differential_run_against_the_required_base_verifies(self):
        self.assertTrue(self.verify_scope(self.differential(_FORGE_BASE), critical_base=_FORGE_BASE))

    def test_full_scope_audit_is_not_a_differential_result(self):
        self.assertFalse(self.verify_scope(self.AUDIT, critical_base=_FORGE_BASE))

    def test_differential_run_against_another_base_is_rejected(self):
        self.assertFalse(self.verify_scope(self.differential(_OTHER_BASE), critical_base=_FORGE_BASE))

    def test_unresolvable_required_base_is_rejected(self):
        self.assertFalse(self.verify_scope(self.differential(_FORGE_BASE), critical_base=""))

    def test_requirement_naming_no_base_keeps_the_gate_name_rule(self):
        self.assertTrue(self.verify_scope(self.AUDIT), "a requirement without a base is not a differential one")


if __name__ == "__main__":
    unittest.main(verbosity=2)
