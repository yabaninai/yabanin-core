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
import threading
import time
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


def build_image_tar(path, subject_bytes=b"probe release subject\n", legacy_manifest=True):
    """Minimal OCI layout archive (blobs/ + index.json + manifest.json +
    oci-layout). One real layer with diff_id-consistent config, so the
    inventory records a genuine diff_id-verified layer proof.

    legacy_manifest=False omits the manifest.json member, producing a PURE
    OCI layout — the shape of buildx `type=oci` exports, which syft's
    docker-archive reader cannot open ("file manifest.json not found in
    tar") and which the inventory must route to oci-archive instead."""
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
                   ("oci-layout", b'{"imageLayoutVersion":"1.0.0"}')]
        if legacy_manifest:
            entries.append(("manifest.json", json.dumps([{
                "Config": "blobs/sha256/" + cfg_dig[7:],
                "RepoTags": ["yabanin-probe:test"],
                "Layers": ["blobs/sha256/" + layer_dig[7:]]}]).encode()))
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
        # a docker-save archive (hybrid: manifest.json + OCI layout) keeps the
        # docker-archive syft reader
        self.assertEqual(assets["images"][0]["syft_scheme"], "docker-archive")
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

    def test_pure_oci_layout_tar_routes_to_oci_archive(self):
        """A buildx type=oci export (index.json + oci-layout, NO manifest.json)
        must scan through the oci-archive syft reader while keeping the same
        index.json-driven diff_id layer proof the docker-save form gets."""
        fx = self.fixture()
        build_image_tar(fx.base / "probe-oci.tar", legacy_manifest=False)
        fx.image_tar = fx.base / "probe-oci.tar"
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        inv = fx.release / "delivered-inventory"
        assets = json.loads((inv / "asset-inventory.json").read_text())
        rec = assets["images"][0]
        self.assertEqual(rec["syft_scheme"], "oci-archive")
        self.assertEqual(rec["tar"], str(fx.image_tar))
        image = rec["images"][0]
        self.assertTrue(image["layers"], "layer proof must exist for the OCI layout")
        self.assertTrue(all(l["diff_id_match"] for l in image["layers"]))
        # the subject was actually scanned by syft and bound into the chain
        subjects = json.loads((inv / "SBOM-SUBJECTS.json").read_text())
        subject = next(s for s in subjects["subjects"] if s["subject"] == "probe-oci.tar")
        self.assertEqual(subject["kind"], "image")
        sbom = json.loads((inv / subject["sbom_spdx"]).read_text())
        self.assertEqual(sbom.get("name"), "probe-oci.tar")
        self.assertTrue(sbom.get("packages"), "syft oci-archive must catalog packages")

    def test_indexless_image_tar_refused(self):
        """Neither a docker-save nor an OCI layout: a legacy tar without
        index.json carries no digest-mapped layer descriptors, so no layer
        proof is possible — refused by name, never silently accepted."""
        fx = self.fixture()
        with tarfile.open(fx.base / "legacy.tar", "w", format=tarfile.USTAR_FORMAT) as tf:
            info = tarfile.TarInfo("oci-layout")
            payload = b'{"imageLayoutVersion":"1.0.0"}'
            info.size = len(payload)
            tf.addfile(info, io.BytesIO(payload))
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--image-tar", str(fx.base / "legacy.tar"),
                          env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("no index.json", proc.stderr)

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

    def go_sum_line(self, module=None):
        """Real dirhash (golang.org/x/mod/sumdb/dirhash h1) of the zip."""
        name = module or self.MODULE
        zip_path = self.base / ("module-cache/cache/download/%s/@v/%s.zip"
                                % (cache_escape(name), self.VERSION))
        h = []
        with zipfile.ZipFile(zip_path) as zf:
            for info in sorted(zf.infolist(), key=lambda i: i.filename):
                if info.is_dir():
                    continue
                digest = hashlib.sha256(zf.read(info.filename)).hexdigest()
                h.append(digest + "  " + info.filename + "\n")
        digest = hashlib.sha256("".join(h).encode()).digest()
        return "%s  %s  h1:%s" % (name, self.VERSION,
                                  base64.standard_b64encode(digest).decode())

    def write_module_zips(self, names, license_files=("LICENSE",)):
        """Batch zip writer for the many-module controls: one zip per name in
        the real case-encoded cache layout. Returns the cache dir and the
        matching go.sum h1 lines (one per module, input order)."""
        cache = self.base / "module-cache"
        lines = []
        for name in names:
            mod_root = cache / "cache/download" / cache_escape(name) / "@v"
            mod_root.mkdir(parents=True, exist_ok=True)
            zip_path = mod_root / ("%s.zip" % self.VERSION)
            with zipfile.ZipFile(zip_path, "w") as zf:
                for fname in license_files:
                    zf.writestr("%s@%s/%s" % (name, self.VERSION, fname),
                                "MIT License\n\nprobe module text %s\n" % name)
            lines.append(self.go_sum_line(module=name))
        return cache, lines

    def extend_modules(self, count):
        """Catalog `count` extra third-party Go modules in the subject SBOM
        and rebind SBOM-SUBJECTS.json to the rewritten bytes. Audit rows are
        the caller's job. Returns the module names (sorted)."""
        names = ["%s-%03d" % (self.MODULE, i) for i in range(count)]
        spdx_path = self.inv / ("sbom/%s.spdx.json" % SUBJECT)
        doc = json.loads(spdx_path.read_text())
        for name in names:
            doc["packages"].append({
                "SPDXID": "SPDXRef-Package-" + name.replace(".", "-"),
                "name": name, "versionInfo": self.VERSION,
                "externalRefs": [{"referenceCategory": "PACKAGE_MANAGER",
                                  "referenceType": "purl",
                                  "referenceLocator": "pkg:golang/%s@%s"
                                                      % (name, self.VERSION)}]})
        spdx_path.write_text(json.dumps(doc, indent=1) + "\n")
        subjects_path = self.inv / "SBOM-SUBJECTS.json"
        subj = json.loads(subjects_path.read_text())
        subj["subjects"][0]["sbom_spdx_sha256"] = sha256_file(spdx_path)
        subjects_path.write_text(json.dumps(subj, indent=2, sort_keys=True) + "\n")
        return names

    def cover_in_sums(self, *rels):
        """Forger helper: append true-digest SHA256SUMS-FULL entries for the
        given release-relative paths (digest over the bytes a reader would
        see — symlinks included), so ONLY a binding check can still refuse."""
        full = self.release / "SHA256SUMS-FULL"
        lines = full.read_text().splitlines()
        for rel in rels:
            lines.append("%s  %s" % (sha256_file(self.release / rel), rel))
        full.write_text("\n".join(lines) + "\n")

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

    def test_map_refuses_symlinked_output(self):
        # n2: the map is a digest input — a pre-placed symlink at its output
        # path would redirect it outside the release set. Refuse, never write.
        fx = self.fixture()
        fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                         "status": "allowed", "license": "MIT"}])
        fx.write_notices()
        outside = fx.base / "stolen-map.json"
        outside.write_text("original outside bytes\n")
        (fx.inv / "runtime-dependency-map.json").symlink_to(outside)
        proc = run_script("runtime_dependency_map.sh", "--release-dir", str(fx.release),
                          "--audit", str(fx.audit), "--commit", COMMIT,
                          "--module", "github.com/reireirei/yabanin")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("symlink", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertEqual(outside.read_text(), "original outside bytes\n",
                         "the map must not be written through the link")
        # the link itself must still be the only entry at the output path
        self.assertTrue((fx.inv / "runtime-dependency-map.json").is_symlink())

    def test_map_names_malformed_inputs(self):
        # n4: malformed SBOM-SUBJECTS.json / audit shapes must fail with a
        # NAMED refusal — never a KeyError/AttributeError traceback — and
        # must not write a map.
        for mutation, needle in (
            ("subjects-list", "no usable subjects array"),
            ("subjects-missing-key", "no usable subjects array"),
            ("audit-list", "carries no inventory list"),
        ):
            with self.subTest(mutation=mutation):
                fx = self.fixture()
                fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                                 "status": "allowed", "license": "MIT"}])
                fx.write_notices()
                if mutation.startswith("subjects"):
                    doc = json.loads((fx.inv / "SBOM-SUBJECTS.json").read_text())
                    if mutation == "subjects-list":
                        doc = []
                    else:
                        del doc["subjects"]
                    (fx.inv / "SBOM-SUBJECTS.json").write_text(
                        json.dumps(doc, indent=2, sort_keys=True) + "\n")
                else:
                    fx.audit.write_text("[]\n")
                proc = run_script("runtime_dependency_map.sh",
                                  "--release-dir", str(fx.release),
                                  "--audit", str(fx.audit), "--commit", COMMIT,
                                  "--module", "github.com/reireirei/yabanin")
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertIn(needle, proc.stderr)
                self.assertNotIn("Traceback", proc.stdout + proc.stderr)
                self.assertFalse((fx.inv / "runtime-dependency-map.json").exists(),
                                 "a refused map must not be written")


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

    def test_assemble_refuses_symlinked_outputs(self):
        # n2: a pre-placed symlink at ANY path the assembler writes must be
        # refused before any byte moves — a link would silently redirect the
        # normalized SBOMs, receipt, consolidated doc, handoff or sums outside
        # the verified set. Regular files stay legal (rerun-overwrite case).
        for label in ("sbom-normalized-dir", "sbom-normalized-file", "receipt",
                      "consolidated", "handoff", "sha256sums-full"):
            with self.subTest(case=label):
                fx = self.fixture()
                tree, _cache = fx.prepared(self)
                inv_name = {
                    "sbom-normalized-dir": "sbom-normalized",
                    "sbom-normalized-file": "sbom-normalized/%s.spdx.json" % SUBJECT,
                    "receipt": "sbom-normalization-receipt.json",
                    "consolidated": "sbom-delivered-consolidated.spdx.json",
                    "handoff": "sbom-handoff.json",
                }.get(label)
                link = (fx.inv / inv_name) if inv_name else (fx.release / "SHA256SUMS-FULL")
                outside = fx.base / ("stolen-" + label)
                if label == "sbom-normalized-dir":
                    outside.mkdir()
                    (outside / "canary.txt").write_text("untouched\n")
                else:
                    outside.write_text("original outside bytes\n")
                link.parent.mkdir(parents=True, exist_ok=True)
                link.symlink_to(outside)
                proc = fx.run_assemble(tree)
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertIn("symlink", proc.stderr)
                self.assertNotIn("Traceback", proc.stdout + proc.stderr)
                if label == "sbom-normalized-dir":
                    self.assertEqual(sorted(p.name for p in outside.iterdir()),
                                     ["canary.txt"],
                                     "normalized SBOMs must not be written "
                                     "through the link")
                else:
                    self.assertEqual(outside.read_text(), "original outside bytes\n",
                                     "bytes must not be written through the link")

    def test_assemble_names_malformed_map_shapes(self):
        # n4: a malformed runtime-dependency-map.json must fail with a NAMED
        # refusal — never an AttributeError/KeyError traceback.
        for mutation, needle in (
            ("root-list", "not a JSON object"),
            ("families-string", "map families is not an object"),
            ("go-list", "map families.go is not an object"),
            ("packages-missing", "not a usable module list"),
        ):
            with self.subTest(mutation=mutation):
                fx = self.fixture()
                fx.write_audit([{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                                 "status": "allowed", "license": "MIT"}])
                fx.write_notices()
                self.assertEqual(self.run_map(fx).returncode, 0)
                doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
                if mutation == "root-list":
                    doc = []
                elif mutation == "families-string":
                    doc["families"] = "gone"
                elif mutation == "go-list":
                    doc["families"]["go"] = []
                else:
                    del doc["families"]["go"]["packages"]
                (fx.inv / "runtime-dependency-map.json").write_text(
                    json.dumps(doc, indent=2, sort_keys=True) + "\n")
                tree = fx.write_source_tree("")
                (fx.base / "module-cache").mkdir(exist_ok=True)
                proc = fx.run_assemble(tree)
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertIn(needle, proc.stderr)
                self.assertNotIn("Traceback", proc.stdout + proc.stderr)

    def test_assemble_verify_never_sweeps_or_writes(self):
        # n5: --verify is a read-only mode — the stale delivered-inventory/tmp-*
        # sweep (a build-mode retry convenience) must NOT run in it.
        fx = self.fixture()
        tree = fx.assembled(self)
        (fx.inv / "tmp-stale-from-crash").write_text("interrupted run leftover\n")
        before = tree_snapshot(fx.release)
        proc = fx.run_assemble(tree, extra=("--verify",))
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("handoff digests match", proc.stdout)
        after = tree_snapshot(fx.release)
        self.assertEqual(before, after,
                         "--verify must not modify the release tree: the stale "
                         "tmp-* sweep must not run in the read-only mode")


class PassTwoH1ReverifyTests(unittest.TestCase):
    """n1: pass 2 must verify the H1 of the EXACT bytes it extracts. A zip
    swapped between the go.sum verification pass and the extraction pass
    (write access to the module cache mid-run) must never reach the bundle —
    on an unverified extraction the receipt's zip_h1_verified=true over-claims
    and tampered license text is bundled gate-green."""

    MODULES = 400

    def fixture(self):
        tmp = tempfile.TemporaryDirectory(prefix="rel-pass2-tools-")
        self.addCleanup(tmp.cleanup)
        return SyntheticInventoryFixture(tmp.name)

    def big_fixture(self, case):
        """The probe module plus MODULES cataloged extras: audit rows, SBOM
        packages, rebound subject digests, module zips + go.sum all written.
        Returns (fx, source_tree, cache, module_names)."""
        fx = self.fixture()
        names = fx.extend_modules(self.MODULES)
        rows = [{"scope": ".", "dependency": "%s@%s" % (fx.MODULE, fx.VERSION),
                 "status": "allowed", "license": "MIT"}]
        rows += [{"scope": ".", "dependency": "%s@%s" % (n, fx.VERSION),
                  "status": "allowed", "license": "MIT"} for n in names]
        fx.write_audit(rows)
        fx.write_notices()
        map_proc = run_script("runtime_dependency_map.sh",
                              "--release-dir", str(fx.release),
                              "--audit", str(fx.audit), "--commit", COMMIT,
                              "--module", "github.com/reireirei/yabanin")
        case.assertEqual(map_proc.returncode, 0, map_proc.stdout + map_proc.stderr)
        cache, lines = fx.write_module_zips([fx.MODULE] + names)
        tree = fx.write_source_tree("\n".join(lines) + "\n")
        return fx, tree, cache, names

    def test_many_module_fixture_assembles_clean(self):
        # Green control: the identical many-module fixture without a swap
        # assembles clean — any refusal below is caused by the swap.
        fx, tree, _cache, _names = self.big_fixture(self)
        proc = fx.run_assemble(tree)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        manifest = json.loads((fx.inv / "license-bundle/"
                               "license-bundle-manifest.json").read_text())
        self.assertEqual(len(manifest["modules"]), self.MODULES + 1)

    def test_zip_swap_garbage_bytes_named_refusal(self):
        # n1 (BadZipFile branch): a swap that leaves a NON-zip file at the
        # path must produce the named "unreadable" refusal — never a zipfile
        # traceback.
        fx, tree, cache, names = self.big_fixture(self)
        last_zip = (cache / "cache/download" / cache_escape(names[-1]) / "@v"
                    / (fx.VERSION + ".zip"))
        swapped = threading.Event()

        def swapper():
            deadline = time.monotonic() + 180
            while time.monotonic() < deadline and not swapped.is_set():
                tmps = sorted(fx.inv.glob("tmp-bundle-*"))
                if tmps:
                    mods = tmps[0] / "modules"
                    if mods.is_dir() and any(mods.iterdir()):
                        last_zip.write_text("TAMPERED — not a zip file\n")
                        swapped.set()
                        return
                time.sleep(0)

        worker = threading.Thread(target=swapper, daemon=True)
        worker.start()
        proc = fx.run_assemble(tree)
        worker.join(5)
        self.assertTrue(swapped.is_set(),
                        "pass-2 scratch never observed — the swap never fired")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("H1 re-verify", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertFalse((fx.inv / "license-bundle").exists())

    def test_zip_swap_between_passes_blocks(self):
        fx, tree, cache, names = self.big_fixture(self)
        last_zip = (cache / "cache/download" / cache_escape(names[-1]) / "@v"
                    / (fx.VERSION + ".zip"))
        swapped = threading.Event()

        def swapper():
            deadline = time.monotonic() + 180
            while time.monotonic() < deadline and not swapped.is_set():
                tmps = sorted(fx.inv.glob("tmp-bundle-*"))
                if tmps:
                    mods = tmps[0] / "modules"
                    if mods.is_dir() and any(mods.iterdir()):
                        # Pass 2 is mid-flight (first module already staged):
                        # pass 1 is done, and the LAST-sorted zip is only read
                        # at the very end of pass 2 — swap it now.
                        with zipfile.ZipFile(last_zip, "w") as zf:
                            zf.writestr("%s@%s/LICENSE" % (names[-1], fx.VERSION),
                                        "TAMPERED — pass 2 must refuse\n")
                        swapped.set()
                        return
                time.sleep(0)

        worker = threading.Thread(target=swapper, daemon=True)
        worker.start()
        proc = fx.run_assemble(tree)
        worker.join(5)
        self.assertTrue(swapped.is_set(),
                        "pass-2 scratch never observed — the swap never fired "
                        "and this control would be vacuous")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("H1 re-verify", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertFalse((fx.inv / "license-bundle").exists(),
                         "a zip swapped between the passes must never reach "
                         "the delivered bundle")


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

    def test_gate_blocks_smuggled_normalized_sbom(self):
        # n3: sbom-normalized/ is bound to the HANDOFF list, not just to sums
        # coverage — a digest-covered but unlisted SPDX doc must be refused
        # (it is the set the signing stage signs).
        fx = self.green()
        (fx.inv / "sbom-normalized/evil.spdx.json").write_text(
            json.dumps({"smuggled": True}, indent=1) + "\n")
        fx.cover_in_sums("delivered-inventory/sbom-normalized/evil.spdx.json")
        self.blocked(fx, "normalized sbom set contains an unlisted file")

    def test_gate_blocks_smuggled_sbom_file(self):
        # n3: sbom/ is not a mandated walk dir, so a smuggled raw SBOM is
        # invisible to the sums-coverage walk — the subject-list bound set
        # must catch it even with the sums re-signed around it.
        fx = self.green()
        (fx.inv / "sbom/evil.spdx.json").write_text(
            json.dumps({"smuggled": True}, indent=1) + "\n")
        fx.cover_in_sums("delivered-inventory/sbom/evil.spdx.json")
        self.blocked(fx, "sbom dir contains an unlisted file")

    def test_gate_blocks_unlisted_top_level_entry(self):
        # n3: delivered-inventory/ itself must carry no entry outside the
        # documented top-level set (dirs: sbom, sbom-normalized, license-bundle).
        fx = self.green()
        (fx.inv / "evil.json").write_text(json.dumps({"smuggled": True}) + "\n")
        fx.cover_in_sums("delivered-inventory/evil.json")
        self.blocked(fx, "delivered inventory contains an unlisted entry")

    def test_gate_blocks_leftover_tmp_bundle(self):
        # n3: an interrupted-run scratch dir must never survive into a
        # gate-checked set (the top-level allowlist refuses it).
        fx = self.green()
        (fx.inv / "tmp-bundle-stale").mkdir()
        (fx.inv / "tmp-bundle-stale/leftover.json").write_text("{}\n")
        self.blocked(fx, "delivered inventory contains an unlisted entry")

    def test_gate_blocks_symlinked_covered_entry(self):
        # n3: sums coverage hashes THROUGH a symlink, so a digest-consistent
        # link passes a coverage-only walk — the walk must refuse links.
        fx = self.green()
        outside = fx.base / "outside-payload.json"
        outside.write_text("payload bytes outside the inventory\n")
        (fx.inv / "sbom-normalized/evil.spdx.json").symlink_to(outside)
        fx.cover_in_sums("delivered-inventory/sbom-normalized/evil.spdx.json")
        self.blocked(fx, "symlinked entry")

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

    def test_gate_names_malformed_map_shapes(self):
        # n4: a malformed map (non-object root, non-object families.go) must
        # produce a NAMED gate BLOCK — never an AttributeError traceback.
        for mutation, needle in (
            ("root-list", "runtime dependency map is not a JSON object"),
            ("go-list", "runtime dependency map families.go is not an object"),
        ):
            with self.subTest(mutation=mutation):
                fx = self.green()
                doc = json.loads((fx.inv / "runtime-dependency-map.json").read_text())
                if mutation == "root-list":
                    doc = []
                else:
                    doc["families"]["go"] = []
                (fx.inv / "runtime-dependency-map.json").write_text(
                    json.dumps(doc, indent=2, sort_keys=True) + "\n")
                fx.forge_map_bindings()
                proc = self.blocked(fx, needle)
                self.assertNotIn("Traceback", proc.stdout + proc.stderr)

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

    def test_inventory_build_refuses_symlinked_out_dir(self):
        # n2: a pre-placed symlink at OUT_DIR must be refused before any byte
        # moves — the build must never mkdir/write through the link.
        fx = self.fixture()
        outside = fx.base / "stolen-inventory"
        outside.mkdir()
        (outside / "canary.txt").write_text("untouched\n")
        (fx.release / "delivered-inventory").symlink_to(outside)
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("symlink", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertEqual(sorted(p.name for p in outside.iterdir()), ["canary.txt"],
                         "the build must not write through the OUT_DIR link")

    def test_inventory_verify_refuses_symlinked_out_dir(self):
        # n2: even the read-only verify mode must name the link instead of
        # resolving through it (verify never follows OUT_DIR links).
        fx = self.fixture()
        fx.run_inventory(env_extra={"SYFT_BIN": str(self.syft)})
        inv = fx.release / "delivered-inventory"
        inv.rename(fx.base / "real-inventory")
        outside = fx.base / "stolen-inventory"
        outside.mkdir()
        inv.symlink_to(outside)
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--verify")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("symlink", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)

    def test_inventory_verify_does_not_create_out_dir(self):
        # n5-adjacent: --verify is strictly read-only — run against a release
        # with NO inventory it must refuse without creating delivered-inventory/.
        fx = self.fixture()
        proc = run_script("delivered_inventory.sh", "--release-dir", str(fx.release),
                          "--verify")
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("not found", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertFalse((fx.release / "delivered-inventory").exists(),
                         "--verify must not create the inventory directory")

    def test_inventory_refuses_symlinked_sbom_output(self):
        # n2: the per-subject SBOM redirects ($OUT_DIR/sbom/*.spdx.json et al)
        # must be link-checked BEFORE the scanner runs — the refusal must be
        # named and the link target must stay byte-identical.
        fx = self.fixture()
        outside = fx.base / "stolen-sbom.json"
        outside.write_text("original outside bytes\n")
        link = fx.release / ("delivered-inventory/sbom/%s.spdx.json" % SUBJECT)
        link.parent.mkdir(parents=True)
        link.symlink_to(outside)
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("symlink", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertEqual(outside.read_text(), "original outside bytes\n",
                         "the scanner output must not be written through the link")

    def test_inventory_refuses_symlinked_sha256sums_full(self):
        # n2 (fixed build outputs): stage 5 rewrites SHA256SUMS-FULL in the
        # release set — a pre-placed link there would redirect the signed
        # sums outside the tree. Refuse before any scanner runs.
        fx = self.fixture()
        outside = fx.base / "stolen-sums"
        outside.write_text("original outside bytes\n")
        (fx.release / "SHA256SUMS-FULL").symlink_to(outside)
        proc = fx.run_inventory(env_extra={"SYFT_BIN": str(self.syft)})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("symlink", proc.stderr)
        self.assertNotIn("Traceback", proc.stdout + proc.stderr)
        self.assertEqual(outside.read_text(), "original outside bytes\n",
                         "the sums must not be written through the link")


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
