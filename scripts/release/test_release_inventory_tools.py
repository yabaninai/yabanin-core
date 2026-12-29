#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Release-inventory tool chain: delivered_inventory.sh →
runtime_dependency_map.sh → assemble_bundle.sh → release_gate_check.sh.

The controls build a fake release set (payload bytes, SHA256SUMS, recipe,
audit, notice draft) plus a minimal hand-rolled OCI-layout image archive and
a gzipped npm tarball, then assert the CHAIN contract:

* the green path produces every delivered-inventory output the release gate
  demands and the gate reaches GREEN;
* inventory reruns with a fixed SOURCE_DATE_EPOCH converge byte-for-byte
  (SBOM-SUBJECTS.json and SHA256SUMS-FULL digests stable);
* each guard blocks its deliberate mutant with a named refusal: missing
  image tar / npm tarball, syft pin violations (the `go version -m`
  buildinfo fallback is NOT a full SBOM), a buildinfo-fallback generator
  record, subject bytes / tarball digests drifting after inventory, a
  SHA256SUMS-FULL entry that does not cover its asset, audit coverage gaps
  and NOTICE provenance mismatches in the dependency map, and unverified
  module-cache zips / missing license texts in the bundle assembly;
* the generator pin is a BYTE verdict: a stub reporting the pinned version
  string with different bytes is refused, the explicit override records
  generator_pin_digest_verified=none and the release gate BLOCKs it;
* the standalone `--verify` modes re-check recorded digests without any
  scanner and refuse drift with named refusals;
* the gate refuses a dependency map that is not a clean verdict, an audit
  digest absent from the notice bytes, an unbound/foreign handoff carry
  block, and a license bundle containing files the handoff does not list —
  even when a forger rebinds every digest the handoff records;
* assembly refuses to reuse an existing bundle (fail closed), rebuilds the
  bundle manifest byte-identically from the same verified inputs, and
  writes nothing outside the release inventory.

Real-scanner legs resolve the pinned syft via scripts/quality/tests/
syft_provision.py (SYFT_BIN, PATH, or bounded provisioning — never a skip);
the map/bundle negative controls run against synthetic delivered-inventory
fixtures so they exercise the consumers' own parsing rules without needing
the scanner. The fixture subject deliberately uses a non-gateway name, so
the gate's residency profile pins (covered separately by
scripts/quality/tests/test_residency_distribution.py) are not in scope here.
"""
import base64
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zipfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts/quality/tests"))
import syft_provision  # noqa: E402

RELEASE = ROOT / "scripts/release"
SDE = "1700000000"
COMMIT = "0123456789abcdef0123456789abcdef01234567"
AUDIT_SHA = "deadbeef" * 8
SUBJECT = "probebin"  # deliberately NOT a gateway name (no profile pins)


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def tree_snapshot(root):
    """Snapshot a tree as {relative path: "dir" | sha256} for stray-write
    comparison (what changed where, not just what exists)."""
    snap = {}
    for dirpath, dirnames, filenames in os.walk(root):
        for d in dirnames:
            snap[os.path.relpath(os.path.join(dirpath, d), root)] = "dir"
        for f in filenames:
            snap[os.path.relpath(os.path.join(dirpath, f), root)] = sha256_file(
                os.path.join(dirpath, f))
    return snap


def run_script(script, *args, env_extra=None, cwd=None):
    env = dict(os.environ)
    env["SOURCE_DATE_EPOCH"] = SDE
    if env_extra:
        env.update(env_extra)
    return subprocess.run(["bash", str(RELEASE / script), *args],
                          capture_output=True, text=True, env=env,
                          cwd=str(cwd or ROOT), timeout=900)


def blob_dict(obj):
    data = json.dumps(obj, separators=(",", ":"), sort_keys=True).encode()
    return data, "sha256:" + hashlib.sha256(data).hexdigest()


def build_layer_tar(files):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.USTAR_FORMAT) as tf:
        for name, data, mode in files:
            info = tarfile.TarInfo(name)
            info.size = len(data)
            info.mode = mode
            tf.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def build_image_tar(path, subject_bytes=b"probe release subject\n"):
    """Minimal OCI layout archive (blobs/ + index.json + manifest.json +
    oci-layout). One real layer with diff_id-consistent config, so the
    inventory records a genuine diff_id-verified layer proof."""
    layer = build_layer_tar([("etc/marker", subject_bytes, 0o644)])
    layer_dig = "sha256:" + hashlib.sha256(layer).hexdigest()
    cfg, cfg_dig = blob_dict({"architecture": "amd64", "os": "linux",
                              "rootfs": {"type": "layers", "diff_ids": [layer_dig]}})
    man, man_dig = blob_dict({
        "schemaVersion": 2,
        "config": {"mediaType": "application/vnd.oci.image.config.v1+json",
                   "digest": cfg_dig, "size": len(cfg)},
        "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar",
                    "digest": layer_dig, "size": len(layer)}]})
    index, index_dig = blob_dict({
        "schemaVersion": 2,
        "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json",
                       "digest": man_dig, "size": len(man),
                       "platform": {"architecture": "amd64", "os": "linux"}}]})
    with tarfile.open(path, "w", format=tarfile.USTAR_FORMAT) as tf:
        for name in ("blobs/", "blobs/sha256/"):
            info = tarfile.TarInfo(name)
            info.type = tarfile.DIRTYPE
            info.mode = 0o755
            tf.addfile(info)
        entries = [("blobs/sha256/" + layer_dig[7:], layer),
                   ("blobs/sha256/" + cfg_dig[7:], cfg),
                   ("blobs/sha256/" + man_dig[7:], man),
                   ("blobs/sha256/" + index_dig[7:], index),
                   ("index.json", index),
                   ("oci-layout", b'{"imageLayoutVersion":"1.0.0"}'),
                   ("manifest.json", json.dumps([{
                       "Config": "blobs/sha256/" + cfg_dig[7:],
                       "RepoTags": ["yabanin-probe:test"],
                       "Layers": ["blobs/sha256/" + layer_dig[7:]]}]).encode())]
        for name, data in entries:
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tf.addfile(info, io.BytesIO(data))


def build_npm_tarball(path):
    with tarfile.open(path, "w:gz", format=tarfile.USTAR_FORMAT) as tf:
        pkg = json.dumps({"name": "@yabanin/probe-sdk", "version": "0.0.1",
                          "main": "index.js"}).encode() + b"\n"
        for name, data in (("package/package.json", pkg),
                           ("package/index.js", b"module.exports = {};\n")):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tf.addfile(info, io.BytesIO(data))


class ChainFixture:
    """One fake release set + the three tool runs. Reused by the green-path
    control and by each mutant (every mutant gets its own fixture, so a
    deliberate break never leaks into another control)."""

    def __init__(self, base):
        self.base = Path(base)
        self.release = self.base / "release"
        self.release.mkdir(parents=True)
        self.subject_path = self.release / SUBJECT
        self.subject_path.write_bytes(b"synthetic delivered subject bytes\n")
        (self.release / "SHA256SUMS").write_text(
            "%s  %s\n" % (sha256_file(self.subject_path), SUBJECT))
        (self.release / "recipe.json").write_text(json.dumps(
            {"targets": ["%s=cmd/%s" % (SUBJECT, SUBJECT)], "git_commit": COMMIT}) + "\n")
        self.image_tar = self.base / "probe-image.tar"
        build_image_tar(self.image_tar)
        self.npm_tar = self.base / "probe-sdk-0.0.1.tgz"
        build_npm_tarball(self.npm_tar)
        self.audit = self.base / "audit.json"
        self.audit.write_text(json.dumps({
            "schema_version": 1, "source_sha256": AUDIT_SHA, "mode": "release",
            "exit_code": 0, "inventory": [], "findings": [], "errors": [],
            "release_gaps": []}, indent=2) + "\n")
        (self.release / "THIRD-PARTY-NOTICES.md").write_text(
            "# probe notices\n\nAudit state: source_sha256=%s\n" % AUDIT_SHA)
        self.source_tree = self.base / "source-tree"
        (self.source_tree / ".git").mkdir(parents=True)
        (self.source_tree / "go.mod").write_text(
            "module github.com/reireirei/yabanin\n\ngo 1.27.5\n")
        (self.source_tree / "go.sum").write_text("")
        shutil.copy2(ROOT / "LICENSE", self.source_tree / "LICENSE")
        self.module_cache = self.base / "module-cache"
        self.module_cache.mkdir()

    def run_inventory(self, env_extra=None):
        return run_script("delivered_inventory.sh", "--release-dir", str(self.release),
                          "--image-tar", str(self.image_tar),
                          "--npm-tarball", str(self.npm_tar),
                          env_extra=env_extra)

    def run_map(self, env_extra=None):
        return run_script("runtime_dependency_map.sh", "--release-dir", str(self.release),
                          "--audit", str(self.audit), "--commit", COMMIT,
                          env_extra=env_extra)

    def run_assemble(self, env_extra=None):
        return run_script("assemble_bundle.sh", "--release-dir", str(self.release),
                          "--source-tree", str(self.source_tree),
                          "--module-cache", str(self.module_cache),
                          env_extra=env_extra)

    def run_gate(self):
        return run_script("release_gate_check.sh", "--release-dir", str(self.release),
                          env_extra={"SOURCE_DATE_EPOCH": ""})

    def run_chain(self, env_extra=None):
        for step in (self.run_inventory(env_extra), self.run_map(env_extra),
                     self.run_assemble(env_extra)):
            if step.returncode != 0:
                return step
        return self.run_gate()


_PINNED_SYFT = {}


def pinned_syft(case):
    """Pinned scanner for the real-scanner controls: SYFT_BIN/PATH first
    (each candidate must BE the exact pin), then one bounded provisioning
    per process. The binary is cached process-wide on purpose —
    provision_pinned_syft registers cleanup on the *calling* case, which
    would delete the extracted binary while later controls still run it."""
    if "bin" not in _PINNED_SYFT:
        _PINNED_SYFT["bin"] = syft_provision.locate_pinned_syft(
            case,
            provisioner=lambda _case: syft_provision.provision_pinned_syft(None))
    return _PINNED_SYFT["bin"]


class ReleaseInventoryToolChain(unittest.TestCase):
    """Green path + rerun determinism + input guards (real pinned syft)."""

    @classmethod
    def setUpClass(cls):
        cls._tmp = tempfile.TemporaryDirectory(prefix="rel-inv-tools-")
        cls.addClassCleanup(cls._tmp.cleanup)

    def fixture(self):
        tmp = tempfile.TemporaryDirectory(prefix="rel-inv-chain-")
        self.addCleanup(tmp.cleanup)
        return ChainFixture(tmp.name)

    @property
    def syft(self):
        return pinned_syft(self)

    def test_full_chain_reaches_gate_green(self):
        fx = self.fixture()
        green = fx.run_chain(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        self.assertIn("gate: GREEN", green.stdout, green.stdout + green.stderr)
        # every gate-mandated delivered-inventory output exists
        inv = fx.release / "delivered-inventory"
        for rel in ("SBOM-SUBJECTS.json", "asset-inventory.json", "cache-scan.json",
                    "coverage-report.json", "runtime-dependency-map.json",
                    "sbom-normalization-receipt.json",
                    "sbom-delivered-consolidated.spdx.json",
                    "sbom-handoff.json",
                    "sbom-normalized/%s.spdx.json" % SUBJECT,
                    "license-bundle/THIRD-PARTY-LICENSES-FULL.md",
                    "license-bundle/license-bundle-manifest.json",
                    "license-bundle/project/LICENSE"):
            self.assertTrue((inv / rel).is_file(), rel)
        subjects = json.loads((inv / "SBOM-SUBJECTS.json").read_text())
        self.assertEqual({s["subject"] for s in subjects["subjects"]},
                         {SUBJECT, "probe-image.tar", "probe-sdk-0.0.1.tgz"})
        assets = json.loads((inv / "asset-inventory.json").read_text())
        image = assets["images"][0]["images"][0]
        self.assertTrue(image["layers"], "layer proof must exist")
        self.assertTrue(all(l["diff_id_match"] for l in image["layers"]))
        handoff = json.loads((inv / "sbom-handoff.json").read_text())
        self.assertEqual(handoff["notice_bundle"]["THIRD-PARTY-NOTICES.md"],
                         sha256_file(fx.release / "THIRD-PARTY-NOTICES.md"))

    def test_inventory_rerun_converges_byte_for_byte(self):
        fx = self.fixture()
        env = {"SYFT_BIN": str(self.syft)}
        first = fx.run_inventory(env)
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        subjects_1 = sha256_file(fx.release / "delivered-inventory/SBOM-SUBJECTS.json")
        full_1 = sha256_file(fx.release / "SHA256SUMS-FULL")
        second = fx.run_inventory(env)
        self.assertEqual(second.returncode, 0, second.stdout + second.stderr)
        self.assertEqual(subjects_1,
                         sha256_file(fx.release / "delivered-inventory/SBOM-SUBJECTS.json"))
        self.assertEqual(full_1, sha256_file(fx.release / "SHA256SUMS-FULL"))

    def test_missing_image_tar_refused(self):
        fx = self.fixture()
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--image-tar", str(fx.base / "absent.tar"),
                          env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("input file not found", proc.stderr)

    def test_missing_npm_tarball_refused(self):
        fx = self.fixture()
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--npm-tarball", str(fx.base / "absent.tgz"),
                          env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("input file not found", proc.stderr)

    def test_syft_absent_refused_not_buildinfo_fallback(self):
        fx = self.fixture()
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          env_extra={"SYFT_BIN": str(fx.base / "no-such-syft")})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("SYFT_BIN is not an executable file", proc.stderr)

    def test_unpinned_syft_refused(self):
        fx = self.fixture()
        stub = fx.base / "syft-stub"
        stub.write_text("#!/bin/sh\n"
                        "[ \"$1\" = version ] && printf 'Application:   syft\\nVersion:       0.0.0\\n'\n"
                        "exit 0\n")
        stub.chmod(0o755)
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(stub)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("does not match the repository pin", proc.stderr)
        self.assertIn("RELEASE_SYFT_ALLOW_UNPINNED", proc.stderr)

    def test_pinned_syft_override_allows_run_to_proceed(self):
        fx = self.fixture()
        stub = fx.base / "syft-stub"
        stub.write_text("#!/bin/sh\n"
                        "[ \"$1\" = version ] && printf 'Application:   syft\\nVersion:       0.0.0\\n'\n"
                        "exit 0\n")
        stub.chmod(0o755)
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(stub),
                                           "RELEASE_SYFT_ALLOW_UNPINNED": "1"})
        # the pin guard did NOT hard-fail: the run proceeded past it with the
        # override WARN recorded, then failed later because the stub cannot
        # emit real SBOMs — exactly the explicit-override contract
        self.assertIn("override recorded in SBOM-SUBJECTS.json metadata", proc.stderr)
        self.assertNotIn("install the pinned scanner or export "
                         "RELEASE_SYFT_ALLOW_UNPINNED", proc.stderr)

    def test_buildinfo_fallback_generator_blocks_gate(self):
        fx = self.fixture()
        green = fx.run_chain(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        subj = fx.release / "delivered-inventory/SBOM-SUBJECTS.json"
        doc = json.loads(subj.read_text())
        doc["metadata"]["generator"] = "go-buildinfo"
        doc["metadata"]["buildinfo_is_full_sbom"] = True
        subj.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n")
        proc = fx.run_gate()
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("not syft — buildinfo fallback is NOT a full SBOM", proc.stdout)
        self.assertIn("buildinfo_is_full_sbom must be explicitly false", proc.stdout)

    def test_digest_mismatched_tarball_blocks_gate(self):
        fx = self.fixture()
        green = fx.run_chain(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        data = bytearray(fx.image_tar.read_bytes())
        data[-1] ^= 0xFF  # flip one byte AFTER the inventory bound it
        fx.image_tar.write_bytes(bytes(data))
        proc = fx.run_gate()
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("subject bytes drifted/foreign: probe-image.tar", proc.stdout)

    def test_sums_full_entry_removal_blocks_gate(self):
        fx = self.fixture()
        green = fx.run_chain(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        full = fx.release / "SHA256SUMS-FULL"
        lines = full.read_text().splitlines(keepends=True)
        kept = [ln for ln in lines
                if not ln.endswith("  delivered-inventory/cache-scan.json\n")]
        self.assertEqual(len(lines) - len(kept), 1, "mutant must remove exactly one entry")
        full.write_text("".join(kept))
        proc = fx.run_gate()
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("mandatory asset NOT covered by SHA256SUMS-FULL: "
                      "delivered-inventory/cache-scan.json", proc.stdout)

    def test_swapped_notice_blocks_gate(self):
        fx = self.fixture()
        green = fx.run_chain(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        notices = fx.release / "THIRD-PARTY-NOTICES.md"
        notices.write_text(notices.read_text() + "post-handoff tampering\n")
        proc = fx.run_gate()
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("swapped/altered NOTICE: THIRD-PARTY-NOTICES.md", proc.stdout)

    def test_assemble_verify_detects_normalized_sbom_drift(self):
        fx = self.fixture()
        green = fx.run_chain(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        norm = fx.release / ("delivered-inventory/sbom-normalized/%s.spdx.json" % SUBJECT)
        norm.write_text(norm.read_text().replace('"spdxVersion"', '"spdxVersion" ') + "\n")
        proc = run_script("assemble_bundle.sh", "--release-dir", str(fx.release),
                          "--source-tree", str(fx.source_tree),
                          "--module-cache", str(fx.module_cache),
                          "--verify")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("handoff digest drift detected", proc.stderr)

    def test_help_contracts(self):
        for script, flag in (("delivered_inventory.sh", "--release-dir"),
                             ("runtime_dependency_map.sh", "--release-dir"),
                             ("runtime_dependency_map.sh", "--audit"),
                             ("assemble_bundle.sh", "--release-dir"),
                             ("assemble_bundle.sh", "--source-date-epoch")):
            proc = run_script(script, "--help", env_extra={"SOURCE_DATE_EPOCH": ""})
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn(flag, proc.stdout,
                          "%s --help must state the exact mandatory input %s" % (script, flag))
        for script in ("delivered_inventory.sh", "runtime_dependency_map.sh",
                       "assemble_bundle.sh"):
            proc = run_script(script, "--not-an-option", env_extra={"SOURCE_DATE_EPOCH": ""})
            self.assertEqual(proc.returncode, 2, proc.stdout + proc.stderr)
            self.assertIn("usage:", proc.stderr)


def cache_escape(s):
    """Go module-cache path encoding (cmd/go EscapePath): every uppercase
    ASCII letter becomes '!' + lowercase, so `Azure` lives at `!azure` on
    disk. The fixture mirrors the real cache layout with this so the
    assembler's OWN lookup logic is what is under test — an implementation
    that ignores the case encoding cannot find the zip at all."""
    return "".join("!" + c.lower() if "A" <= c <= "Z" else c for c in s)


class SyntheticInventoryFixture:
    """A hand-written delivered-inventory (no scanner) for the map/bundle
    consumer controls: one binary subject whose SPDX catalogs a third-party
    Go module + the toolchain stdlib, digests recomputed for every written
    file so the drift teeth stay green until a control breaks them."""

    MODULE = "github.com/x/probe-dep"
    VERSION = "v1.2.3"

    def __init__(self, base, module=None):
        self.base = Path(base)
        if module:
            self.MODULE = module
        self.release = self.base / "release"
        inv = self.inv = self.release / "delivered-inventory"
        (inv / "sbom").mkdir(parents=True)
        self.subject_path = self.release / SUBJECT
        self.subject_path.write_bytes(b"synthetic subject\n")
        (self.release / "SHA256SUMS").write_text(
            "%s  %s\n" % (sha256_file(self.subject_path), SUBJECT))
        spdx = {
            "spdxVersion": "SPDX-2.3", "dataLicense": "CC0-1.0",
            "SPDXID": "SPDXRef-DOCUMENT", "name": SUBJECT,
            "creationInfo": {"created": "2000-01-01T00:00:00Z", "creators": ["Tool: syft"]},
            "packages": [
                {"SPDXID": "SPDXRef-DocumentRoot-File-probebin", "name": SUBJECT,
                 "versionInfo": "sha256:" + sha256_file(self.subject_path)},
                {"SPDXID": "SPDXRef-Package-stdlib", "name": "stdlib",
                 "versionInfo": "go1.27.5",
                 "externalRefs": [{"referenceCategory": "PACKAGE_MANAGER",
                                   "referenceType": "purl",
                                   "referenceLocator": "pkg:golang/stdlib@go1.27.5"}]},
                {"SPDXID": "SPDXRef-Package-module", "name": self.MODULE,
                 "versionInfo": self.VERSION,
                 "externalRefs": [{"referenceCategory": "PACKAGE_MANAGER",
                                   "referenceType": "purl",
                                   "referenceLocator": "pkg:golang/%s@%s" % (self.MODULE, self.VERSION)}]},
            ]}
        cdx = {"bomFormat": "CycloneDX", "specVersion": "1.5", "version": 1,
               "metadata": {"timestamp": "2000-01-01T00:00:00Z"},
               "components": [{"type": "file", "name": SUBJECT, "bom-ref": "ref-1"}]}
        (inv / ("sbom/%s.spdx.json" % SUBJECT)).write_text(json.dumps(spdx, indent=1) + "\n")
        (inv / ("sbom/%s.cdx.json" % SUBJECT)).write_text(json.dumps(cdx, indent=1) + "\n")
        (inv / "cache-scan.json").write_text(json.dumps(
            {"cache_patterns_checked": True, "images": []}, indent=2) + "\n")
        # asset-inventory.json is owned by delivered_inventory.sh in a real
        # run; the synthetic copy carries the shape the gate consumes (an
        # empty image list — no image subjects exist in this fixture).
        (inv / "asset-inventory.json").write_text(json.dumps(
            {"images": []}, indent=2) + "\n")
        (inv / "SBOM-SUBJECTS.json").write_text(json.dumps({
            "subjects": [{
                "subject": SUBJECT, "kind": "binary",
                "reference": str(self.subject_path.resolve()),
                "subject_sha256": sha256_file(self.subject_path),
                "sbom_spdx": "sbom/%s.spdx.json" % SUBJECT,
                "sbom_spdx_sha256": sha256_file(inv / ("sbom/%s.spdx.json" % SUBJECT)),
                "sbom_cdx": "sbom/%s.cdx.json" % SUBJECT,
                "sbom_cdx_sha256": sha256_file(inv / ("sbom/%s.cdx.json" % SUBJECT)),
            }],
            "metadata": {"generator": "syft", "generator_version": "1.57.2",
                         "buildinfo_is_full_sbom": False,
                         "source_only_scan_is_layer_proof": False,
                         "generator_pin_digest_verified": "binary-sha256",
                         "generated_epoch": 1700000000},
        }, indent=2, sort_keys=True) + "\n")
        # coverage-report.json is owned by delivered_inventory.sh in a real
        # run; the synthetic copy carries exactly the fields the gate binds
        # (ok / missing_from_disk / digest_drift) so the negative controls
        # break one field at a time instead of tripping on a missing asset.
        (inv / "coverage-report.json").write_text(json.dumps({
            "sha256sums_full": "SHA256SUMS-FULL", "covered_total": 0,
            "missing_from_disk": [], "digest_drift": [], "ok": True,
        }, indent=2, sort_keys=True) + "\n")
        (self.release / "recipe.json").write_text(json.dumps(
            {"targets": ["%s=cmd/%s" % (SUBJECT, SUBJECT)], "git_commit": COMMIT}) + "\n")
        self.audit = self.base / "audit.json"

    def write_audit(self, rows, source_sha256=AUDIT_SHA):
        self.audit.write_text(json.dumps({
            "schema_version": 1, "source_sha256": source_sha256, "mode": "release",
            "exit_code": 0, "inventory": rows, "findings": [], "errors": [],
            "release_gaps": []}, indent=2) + "\n")

    def write_notices(self, text=None):
        (self.release / "THIRD-PARTY-NOTICES.md").write_text(
            text if text is not None else "# probe notices\n\nsource_sha256=%s\n" % AUDIT_SHA)

    def write_module_zip(self, license_files=("LICENSE",), corrupt_h1=None):
        cache = self.base / "module-cache"
        mod_root = cache / "cache/download" / cache_escape(self.MODULE) / "@v"
        mod_root.mkdir(parents=True, exist_ok=True)
        zip_path = mod_root / ("%s.zip" % self.VERSION)
        with zipfile.ZipFile(zip_path, "w") as zf:
            for fname in license_files:
                zf.writestr("%s@%s/%s" % (self.MODULE, self.VERSION, fname),
                            "MIT License\n\nprobe module text\n")
        lines = [self.go_sum_line()]
        if corrupt_h1:
            lines = ["%s  %s  h1:%s" % (self.MODULE, self.VERSION, corrupt_h1)]
        return cache, zip_path, lines

    def go_sum_line(self):
        """Real dirhash (golang.org/x/mod/sumdb/dirhash h1) of the zip."""
        zip_path = self.base / ("module-cache/cache/download/%s/@v/%s.zip"
                                % (cache_escape(self.MODULE), self.VERSION))
        h = []
        with zipfile.ZipFile(zip_path) as zf:
            for info in sorted(zf.infolist(), key=lambda i: i.filename):
                if info.is_dir():
                    continue
                digest = hashlib.sha256(zf.read(info.filename)).hexdigest()
                h.append(digest + "  " + info.filename + "\n")
        digest = hashlib.sha256("".join(h).encode()).digest()
        return "%s  %s  h1:%s" % (self.MODULE, self.VERSION,
                                  base64.standard_b64encode(digest).decode())

    def write_source_tree(self, go_sum_text, license_file=True):
        tree = self.base / "source-tree"
        (tree / ".git").mkdir(parents=True, exist_ok=True)
        (tree / "go.mod").write_text("module github.com/reireirei/yabanin\n\ngo 1.27.5\n")
        (tree / "go.sum").write_text(go_sum_text)
        if license_file:
            shutil.copy2(ROOT / "LICENSE", tree / "LICENSE")
        return tree

    # -------------------------------------------------- assembly helpers
    def prepared(self, case, corrupt_h1=None, license_files=("LICENSE",)):
        """Audit-covered module + green map + verified module zip + go.sum
        source tree: everything short of the assembly itself. Returns the
        (source_tree, module_cache) pair."""
        self.write_audit([{"scope": ".", "dependency": "%s@%s" % (self.MODULE, self.VERSION),
                           "status": "allowed", "license": "MIT"}])
        self.write_notices()
        map_proc = run_script("runtime_dependency_map.sh",
                              "--release-dir", str(self.release),
                              "--audit", str(self.audit), "--commit", COMMIT,
                              "--module", "github.com/reireirei/yabanin")
        case.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        _cache, _zip, lines = self.write_module_zip(
            license_files=license_files, corrupt_h1=corrupt_h1)
        tree = self.write_source_tree("\n".join(lines) + "\n")
        return tree, self.base / "module-cache"

    def run_assemble(self, tree, extra=()):
        return run_script("assemble_bundle.sh", "--release-dir", str(self.release),
                          "--source-tree", str(tree),
                          "--module-cache", str(self.base / "module-cache"), *extra)

    def assembled(self, case, **kw):
        """prepared() + a successful assembly: a complete gate-ready set."""
        tree, _cache = self.prepared(case, **kw)
        proc = self.run_assemble(tree)
        case.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        return tree

    def forge_map_bindings(self):
        """Rebind every digest a forger CAN reach without touching the gate:
        the handoff dependency_map sha256 and the SHA256SUMS-FULL entry for
        the map. A doctored map therefore stays digest-consistent — only the
        verdict checks themselves can still refuse it."""
        digest = sha256_file(self.inv / "runtime-dependency-map.json")
        h = json.loads((self.inv / "sbom-handoff.json").read_text())
        h["dependency_map"]["sha256"] = digest
        (self.inv / "sbom-handoff.json").write_text(
            json.dumps(h, indent=2, sort_keys=True) + "\n")
        full = self.release / "SHA256SUMS-FULL"
        lines = []
        for line in full.read_text().splitlines():
            if line.endswith("  delivered-inventory/runtime-dependency-map.json"):
                line = "%s  delivered-inventory/runtime-dependency-map.json" % digest
            lines.append(line)
        full.write_text("\n".join(lines) + "\n")


class RuntimeDependencyMapTests(unittest.TestCase):
    """Audit-coverage and NOTICE-provenance guards (no scanner needed)."""

    def fixture(self):
        tmp = tempfile.TemporaryDirectory(prefix="rel-map-tools-")
        self.addCleanup(tmp.cleanup)
        return SyntheticInventoryFixture(tmp.name)

    def test_covered_audit_produces_consistent_map(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices()
        proc = run_script("runtime_dependency_map.sh", "--release-dir", str(fx.release),
                          "--audit", str(fx.audit), "--commit", COMMIT,
                          "--module", "github.com/reireirei/yabanin")
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        doc = json.loads((fx.release / "delivered-inventory/"
                          "runtime-dependency-map.json").read_text())
        self.assertTrue(doc["ok"])
        go = doc["families"]["go"]
        self.assertEqual([p["name"] for p in go["packages"]], [fx.MODULE])
        self.assertEqual([e["name"] for e in go["self_and_toolchain"]], ["stdlib"])
        self.assertTrue(doc["metadata"]["notice_provenance_ok"])

    def test_audit_missing_module_blocks(self):
        fx = self.fixture()
        fx.write_audit([])  # audit does not cover the embedded module
        fx.write_notices()
        proc = run_script("runtime_dependency_map.sh", "--release-dir", str(fx.release),
                          "--audit", str(fx.audit), "--commit", COMMIT,
                          "--module", "github.com/reireirei/yabanin")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("audit_missing=", proc.stderr)
        self.assertIn("%s@%s" % (fx.MODULE, fx.VERSION), proc.stderr)

    def test_notice_provenance_mismatch_blocks(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices("# notices from a DIFFERENT audit\n")
        proc = run_script("runtime_dependency_map.sh", "--release-dir", str(fx.release),
                          "--audit", str(fx.audit), "--commit", COMMIT,
                          "--module", "github.com/reireirei/yabanin")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("notice_provenance_ok=False", proc.stderr)


class AssembleBundleTests(unittest.TestCase):
    """go.sum/module-cache license-bundle guards (no scanner needed)."""

    def fixture(self):
        tmp = tempfile.TemporaryDirectory(prefix="rel-bundle-tools-")
        self.addCleanup(tmp.cleanup)
        return SyntheticInventoryFixture(tmp.name)

    def prepared(self, fx, corrupt_h1=None, license_files=("LICENSE",)):
        """Fixture with an audit-covered module, map + notices written, and a
        module zip in the cache. Returns (proc_source_tree, cache, zip_path)."""
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices()
        map_proc = run_script("runtime_dependency_map.sh",
                              "--release-dir", str(fx.release),
                              "--audit", str(fx.audit), "--commit", COMMIT,
                              "--module", "github.com/reireirei/yabanin")
        self.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        cache, zip_path, lines = fx.write_module_zip(
            license_files=license_files, corrupt_h1=corrupt_h1)
        tree = fx.write_source_tree("\n".join(lines) + "\n")
        return tree, cache, zip_path

    def run_assemble(self, fx, tree, cache, extra=()):
        return run_script("assemble_bundle.sh", "--release-dir", str(fx.release),
                          "--source-tree", str(tree), "--module-cache", str(cache),
                          *extra)

    def test_missing_module_zip_blocks(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices()
        map_proc = run_script("runtime_dependency_map.sh",
                              "--release-dir", str(fx.release),
                              "--audit", str(fx.audit), "--commit", COMMIT,
                              "--module", "github.com/reireirei/yabanin")
        self.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        tree = fx.write_source_tree("")
        (fx.base / "module-cache").mkdir()  # cache exists, zip does not
        proc = self.run_assemble(fx, tree, fx.base / "module-cache")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("module zips missing from cache", proc.stderr)

    def test_go_sum_h1_mismatch_blocks(self):
        fx = self.fixture()
        tree, cache, _zip = self.prepared(fx, corrupt_h1="AAAA" * 16)
        proc = self.run_assemble(fx, tree, cache)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("go.sum H1 mismatch for module zips", proc.stderr)

    def test_no_go_sum_entry_blocks(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices()
        map_proc = run_script("runtime_dependency_map.sh",
                              "--release-dir", str(fx.release),
                              "--audit", str(fx.audit), "--commit", COMMIT,
                              "--module", "github.com/reireirei/yabanin")
        self.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        _cache, _zip, _lines = fx.write_module_zip()
        tree = fx.write_source_tree("")  # go.sum carries no h1 row
        proc = self.run_assemble(fx, tree, fx.base / "module-cache")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("no go.sum h1 entry", proc.stderr)

    def test_module_without_license_text_blocks(self):
        fx = self.fixture()
        tree, cache, _zip = self.prepared(fx, license_files=("README.md",))
        proc = self.run_assemble(fx, tree, cache)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("no license text in module cache", proc.stderr)

    def test_verified_zip_bundles_license_text_and_refreshes_sums(self):
        fx = self.fixture()
        tree, cache, _zip = self.prepared(fx)
        proc = self.run_assemble(fx, tree, cache)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        bundle = fx.release / "delivered-inventory/license-bundle"
        mod_text = bundle / ("modules/%s/%s/LICENSE" % (fx.MODULE, fx.VERSION))
        self.assertTrue(mod_text.is_file())
        self.assertIn("probe module text", mod_text.read_text())
        # SHA256SUMS-FULL refreshed AFTER the bundle outputs: every bundle
        # file is covered, sbom-handoff.json is not
        covered = {}
        for line in (fx.release / "SHA256SUMS-FULL").read_text().splitlines():
            digest, name = line.split("  ", 1)
            covered[name] = digest
        self.assertIn("delivered-inventory/license-bundle/modules/%s/%s/LICENSE"
                      % (fx.MODULE, fx.VERSION), covered)
        self.assertNotIn("delivered-inventory/sbom-handoff.json", covered)
        handoff = json.loads(
            (fx.release / "delivered-inventory/sbom-handoff.json").read_text())
        self.assertEqual(handoff["license_bundle"]["manifest_sha256"],
                         sha256_file(bundle / "license-bundle-manifest.json"))

    def test_source_date_epoch_mandatory(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices()
        map_proc = run_script("runtime_dependency_map.sh",
                              "--release-dir", str(fx.release),
                              "--audit", str(fx.audit), "--commit", COMMIT)
        self.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        tree = fx.write_source_tree("")
        proc = run_script("assemble_bundle.sh", "--release-dir", str(fx.release),
                          "--source-tree", str(tree),
                          env_extra={"SOURCE_DATE_EPOCH": ""})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("SOURCE_DATE_EPOCH not set", proc.stderr)


class AssembleAndMapSemanticsTests(unittest.TestCase):
    """M1/M3 assembly + map-refusal semantics on synthetic sets (no scanner):
    fail-closed bundle reuse, stray bundle files, byte-identical rebuilds,
    refused maps, the strict audit→NOTICE chain and the case-encoded module
    cache lookup."""

    def fixture(self, **kw):
        tmp = tempfile.TemporaryDirectory(prefix="rel-sem-tools-")
        self.addCleanup(tmp.cleanup)
        return SyntheticInventoryFixture(tmp.name, **kw)

    def run_map(self, fx):
        return run_script("runtime_dependency_map.sh", "--release-dir", str(fx.release),
                          "--audit", str(fx.audit), "--commit", COMMIT,
                          "--module", "github.com/reireirei/yabanin")

    def test_refused_map_blocks_assemble(self):
        fx = self.fixture()
        fx.write_audit([])  # audit gap -> the map refuses itself
        fx.write_notices()
        map_proc = self.run_map(fx)
        self.assertEqual(map_proc.returncode, 1, map_proc.stdout + map_proc.stderr)
        doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
        self.assertFalse(doc["ok"], "a refused map must be recorded as ok=false")
        tree = fx.write_source_tree("")
        (fx.base / "module-cache").mkdir()
        proc = fx.run_assemble(tree)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("not a clean verdict", proc.stderr)
        self.assertIn("ok=False", proc.stderr)

    def test_map_audit_without_source_sha_refused(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        audit = json.loads(fx.audit.read_text())
        del audit["source_sha256"]  # provenance row stripped from the audit
        fx.audit.write_text(json.dumps(audit, indent=2) + "\n")
        fx.write_notices()
        proc = self.run_map(fx)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("records no source_sha256", proc.stderr)
        self.assertFalse((fx.inv / "runtime-dependency-map.json").exists(),
                         "a refused map must not be written")

    def test_map_missing_notices_refused(self):
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        # NO THIRD-PARTY-NOTICES.md: the provenance claim is unprovable
        proc = self.run_map(fx)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("THIRD-PARTY-NOTICES.md missing", proc.stderr)
        self.assertFalse((fx.inv / "runtime-dependency-map.json").exists())

    def test_assemble_refuses_existing_bundle_fail_closed(self):
        fx = self.fixture()
        fx.assembled(self)
        tree, _cache = fx.prepared(self)
        proc = fx.run_assemble(tree)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("already exists — failing closed", proc.stderr)

    def test_assemble_verify_detects_stray_bundle_file(self):
        fx = self.fixture()
        tree = fx.assembled(self)
        stray = fx.inv / ("license-bundle/modules/%s/%s/NOTICE-extra.txt"
                          % (fx.MODULE, fx.VERSION))
        stray.parent.mkdir(parents=True, exist_ok=True)
        stray.write_text("added after assembly\n")
        proc = fx.run_assemble(tree, extra=("--verify",))
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("files the verified set does not list", proc.stderr)

    def test_assemble_rerun_byte_identical_manifest(self):
        fx = self.fixture()
        fx.assembled(self)
        manifest = fx.inv / "license-bundle/license-bundle-manifest.json"
        first = manifest.read_bytes()
        shutil.rmtree(fx.inv / "license-bundle")  # simulate a fresh rebuild
        tree, _cache = fx.prepared(self)
        proc = fx.run_assemble(tree)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertEqual(first, manifest.read_bytes(),
                         "the bundle manifest must rebuild byte-identically "
                         "from the same verified inputs (SOURCE_DATE_EPOCH)")

    def test_assemble_writes_only_inside_release_tree(self):
        fx = self.fixture()
        tree, _cache = fx.prepared(self)
        scratch = fx.base / "scratch-tmp"
        scratch.mkdir()  # TMPDIR inside the snapshot: any stray temp shows up
        before = tree_snapshot(fx.base)
        before_inv_top = {p.name for p in fx.inv.iterdir()}
        proc = run_script("assemble_bundle.sh", "--release-dir", str(fx.release),
                          "--source-tree", str(tree),
                          "--module-cache", str(fx.base / "module-cache"),
                          env_extra={"TMPDIR": str(scratch)})
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        after = tree_snapshot(fx.base)
        after_inv_top = {p.name for p in fx.inv.iterdir()}
        # Nothing may be written outside the release inventory at all...
        allowed = ("release/SHA256SUMS-FULL", "release/delivered-inventory/")
        changed = sorted(p for p in set(before) | set(after)
                         if before.get(p) != after.get(p))
        stray = [p for p in changed if not p.startswith(allowed)]
        self.assertEqual(stray, [],
                         "assembly wrote outside the release inventory: %s" % stray)
        # ...and inside the inventory the ONLY new top-level entries are the
        # assembler's documented outputs: scratch stages (tmp-bundle-*) must
        # never survive next to them. (In a real chain delivered_inventory.sh
        # has already written the handoff/normalized outputs, so there the
        # set is just the bundle.)
        self.assertEqual(sorted(after_inv_top - before_inv_top),
                         ["license-bundle", "sbom-delivered-consolidated.spdx.json",
                          "sbom-handoff.json", "sbom-normalization-receipt.json",
                          "sbom-normalized"],
                         "assembly left unexpected entries in the inventory: %s"
                         % sorted(after_inv_top - before_inv_top))

    def test_uppercase_module_cache_lookup(self):
        fx = self.fixture(module="github.com/x/AzureProbe")
        tree, cache = fx.prepared(self)
        escaped_zip = (cache / "cache/download/github.com/x/!azure!probe/@v/v1.2.3.zip")
        self.assertTrue(escaped_zip.is_file(),
                        "fixture must mirror the real case-encoded cache layout")
        proc = fx.run_assemble(tree)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        bundled = fx.inv / ("license-bundle/modules/%s/%s/LICENSE"
                            % (fx.MODULE, fx.VERSION))
        self.assertTrue(bundled.is_file(),
                        "the uppercase module must bundle under its REAL name")
        manifest = json.loads((fx.inv / "license-bundle/"
                               "license-bundle-manifest.json").read_text())
        self.assertEqual([m["module"] for m in manifest["modules"]],
                         [fx.MODULE])

    def test_usage_die_on_missing_option_value(self):
        # m1: a value option without its value must print the usage and exit
        # 2 — never die silently through `set -e` with an empty stderr.
        for script in ("delivered_inventory.sh", "runtime_dependency_map.sh",
                       "assemble_bundle.sh", "release_gate_check.sh"):
            proc = run_script(script, "--release-dir",
                              env_extra={"SOURCE_DATE_EPOCH": ""})
            self.assertEqual(proc.returncode, 2, proc.stdout + proc.stderr)
            self.assertIn("usage:", proc.stderr)


class GateSyntheticTests(unittest.TestCase):
    """Gate-level negatives on a complete synthetic assembled set (no
    scanner): every refusal the review demanded, one broken binding at a
    time, against a fixture whose green control reaches GREEN."""

    def fixture(self):
        tmp = tempfile.TemporaryDirectory(prefix="rel-gate-tools-")
        self.addCleanup(tmp.cleanup)
        return SyntheticInventoryFixture(tmp.name)

    def green(self):
        fx = self.fixture()
        fx.assembled(self)
        proc = run_script("release_gate_check.sh", "--release-dir", str(fx.release),
                          env_extra={"SOURCE_DATE_EPOCH": ""})
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("gate: GREEN", proc.stdout)
        return fx

    def blocked(self, fx, needle):
        proc = run_script("release_gate_check.sh", "--release-dir", str(fx.release),
                          env_extra={"SOURCE_DATE_EPOCH": ""})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("gate: BLOCK", proc.stdout)
        self.assertIn(needle, proc.stdout)
        return proc

    def test_assembled_synthetic_set_reaches_gate_green(self):
        self.green()  # the control: a clean synthetic set passes the gate

    def test_gate_blocks_stray_bundle_file(self):
        fx = self.green()
        (fx.inv / "license-bundle/modules/stowaway.txt").write_text("smuggled\n")
        self.blocked(fx, "license bundle contains an unlisted file")

    def test_gate_blocks_map_not_ok(self):
        fx = self.green()
        doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
        doc["ok"] = False
        (fx.inv / "runtime-dependency-map.json").write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n")
        fx.forge_map_bindings()  # digest-consistent forger: only the verdict bites
        self.blocked(fx, "runtime dependency map is not ok")

    def test_gate_blocks_map_audit_gaps(self):
        fx = self.green()
        doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
        doc["families"]["go"]["audit_missing"] = ["github.com/x/ghost@v9.9.9"]
        (fx.inv / "runtime-dependency-map.json").write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n")
        fx.forge_map_bindings()
        self.blocked(fx, "dependency map audit coverage gaps")

    def test_gate_blocks_map_notice_provenance_not_true(self):
        fx = self.green()
        doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
        doc["metadata"]["notice_provenance_ok"] = False
        (fx.inv / "runtime-dependency-map.json").write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n")
        fx.forge_map_bindings()
        self.blocked(fx, "dependency map NOTICE provenance not proven")

    def test_gate_blocks_foreign_audit_sha(self):
        fx = self.green()
        doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
        doc["metadata"]["audit_source_sha256"] = "f00dfeed" * 8  # NOT in the notice
        (fx.inv / "runtime-dependency-map.json").write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n")
        fx.forge_map_bindings()
        self.blocked(fx, "absent from THIRD-PARTY-NOTICES.md")

    def test_gate_blocks_map_without_audit_sha(self):
        fx = self.green()
        doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
        del doc["metadata"]["audit_source_sha256"]
        (fx.inv / "runtime-dependency-map.json").write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n")
        fx.forge_map_bindings()
        self.blocked(fx, "records no audit_source_sha256")

    def test_gate_blocks_unbound_dependency_map(self):
        fx = self.green()
        h = json.loads((fx.inv / "sbom-handoff.json").read_text())
        del h["dependency_map"]
        (fx.inv / "sbom-handoff.json").write_text(
            json.dumps(h, indent=2, sort_keys=True) + "\n")
        self.blocked(fx, "handoff carries no dependency_map binding")

    def test_gate_blocks_handoff_map_carry_mismatch(self):
        fx = self.green()
        h = json.loads((fx.inv / "sbom-handoff.json").read_text())
        h["dependency_map"]["audit_source_sha256"] = "f00dfeed" * 8
        (fx.inv / "sbom-handoff.json").write_text(
            json.dumps(h, indent=2, sort_keys=True) + "\n")
        self.blocked(fx, "audit_source_sha256 does not match the map")

    def test_gate_blocks_bundle_file_drift(self):
        fx = self.green()
        bundled = fx.inv / ("license-bundle/modules/%s/%s/LICENSE"
                            % (fx.MODULE, fx.VERSION))
        bundled.write_text(bundled.read_text() + "tampered after assembly\n")
        self.blocked(fx, "license bundle file drift")

    def test_gate_blocks_missing_pin_digest_verification(self):
        fx = self.green()
        subj = fx.inv / "SBOM-SUBJECTS.json"
        doc = json.loads(subj.read_text())
        del doc["metadata"]["generator_pin_digest_verified"]
        subj.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n")
        self.blocked(fx, "not byte-verified against the repository syft pin")


class InventoryVerifyTests(unittest.TestCase):
    """delivered_inventory.sh --verify and the syft pin-digest verdict
    (real pinned scanner for the green legs; stubs for the pin refusals)."""

    @classmethod
    def setUpClass(cls):
        cls._tmp = tempfile.TemporaryDirectory(prefix="rel-verify-tools-")
        cls.addClassCleanup(cls._tmp.cleanup)

    def fixture(self):
        tmp = tempfile.TemporaryDirectory(prefix="rel-verify-chain-")
        self.addCleanup(tmp.cleanup)
        return ChainFixture(tmp.name)

    @property
    def syft(self):
        return pinned_syft(self)

    def test_verify_mode_green_then_drift_refused(self):
        fx = self.fixture()
        green = fx.run_inventory(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(green.returncode, 0, green.stdout + green.stderr)
        # Verify mode runs WITHOUT any scanner on purpose: it must never
        # resolve or execute syft to re-check recorded digests.
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--verify")
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("verify OK", proc.stdout + proc.stderr)
        self.assertIn("swapped=0", proc.stdout)
        fx.subject_path.write_bytes(b"tampered payload bytes\n")
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--verify")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("inventory drift detected", proc.stderr)
        self.assertIn("swapped=['%s']" % SUBJECT, proc.stderr)

    def test_same_version_string_different_digest_refused(self):
        fx = self.fixture()
        pin_version = syft_provision.SYFT_PIN
        stub = fx.base / "syft-lookalike"
        stub.write_text("#!/bin/sh\n"
                        "[ \"$1\" = version ] && printf 'Application:   syft\\n"
                        "Version:       %s\\n'\nexit 0\n" % pin_version)
        stub.chmod(0o755)
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(stub)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        # The version string MATCHES the pin; only the byte digest verdict
        # can refuse this binary — a version match alone must never pass.
        self.assertIn("syft binary sha256", proc.stderr)
        self.assertIn("does not match the repository pin", proc.stderr)
        self.assertIn("RELEASE_SYFT_ALLOW_UNPINNED", proc.stderr)

    def test_pin_digest_override_records_none_and_gate_blocks(self):
        fx = self.fixture()
        stub = fx.base / "fake-syft"
        stub.write_text("#!/bin/sh\n"
                        "if [ \"$1\" = version ]; then\n"
                        "    printf 'Application:   syft\\nVersion:       1.57.2\\n'\n"
                        "    exit 0\n"
                        "fi\n"
                        "out=spdx-json; prev=\"\"\n"
                        "for a in \"$@\"; do [ \"$prev\" = \"-o\" ] && out=\"$a\"; prev=\"$a\"; done\n"
                        "if [ \"$out\" = spdx-json ]; then\n"
                        "    printf '%s\\n' '{\"spdxVersion\":\"SPDX-2.3\","
                        "\"dataLicense\":\"CC0-1.0\",\"SPDXID\":\"SPDXRef-DOCUMENT\","
                        "\"name\":\"fake\",\"creationInfo\":{\"created\":\"2000-01-01T00:00:00Z\","
                        "\"creators\":[\"Tool: syft\"]},\"packages\":[]}'\n"
                        "else\n"
                        "    printf '%s\\n' '{\"bomFormat\":\"CycloneDX\",\"specVersion\":\"1.5\","
                        "\"version\":1,\"metadata\":{\"timestamp\":\"2000-01-01T00:00:00Z\"},"
                        "\"components\":[]}'\n"
                        "fi\n")
        stub.chmod(0o755)
        # The override must let the WHOLE chain produce a complete set —
        # provenance recorded honestly, never a silent pass.
        env = {"SYFT_BIN": str(stub), "RELEASE_SYFT_ALLOW_UNPINNED": "1"}
        inv_proc = fx.run_inventory(env)
        self.assertEqual(inv_proc.returncode, 0, inv_proc.stdout + inv_proc.stderr)
        self.assertIn("generator_pin_digest_verified=none", inv_proc.stderr)
        doc = json.loads((fx.release / "delivered-inventory/"
                          "SBOM-SUBJECTS.json").read_text())
        self.assertEqual(doc["metadata"]["generator_pin_digest_verified"], "none")
        # generator_pin_override stays unset: the version matched the pin and
        # the honest record is the digest verdict itself, not a claimed
        # override flag.
        self.assertNotIn("generator_pin_override", doc["metadata"])
        map_proc = fx.run_map(env)
        self.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        asm_proc = fx.run_assemble(env)
        self.assertEqual(asm_proc.returncode, 0, asm_proc.stdout + asm_proc.stderr)
        # The gate must never go GREEN over an inventory whose generator was
        # not byte-verified against the repository pin.
        gate = fx.run_gate()
        self.assertEqual(gate.returncode, 1, gate.stdout + gate.stderr)
        self.assertIn("not byte-verified against the repository syft pin",
                      gate.stdout)


if __name__ == "__main__":
    unittest.main(verbosity=2)
