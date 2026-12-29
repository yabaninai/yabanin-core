# SPDX-License-Identifier: Apache-2.0
"""Check standalone profile requirements in the final distribution inventory."""

import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
GATE = ROOT / "scripts/release/release_gate_check.sh"
PROFILES = tuple(f"packs/residency/{name}.json" for name in (
    "sg_pdpa_mas", "in_dpdp_rbi", "id_pdp", "jp_appi",
)) + tuple(f"packs/verticals/{name}.json" for name in (
    "carbon_brsr", "defense_itar", "education_ferpa", "finance_rbi",
    "halal_bpjph", "healthcare_phi", "legal_privilege",
)) + ("packs/emissions/emission_factors_synthetic.json",)
PACK_DIRECTORIES = ("packs/residency", "packs/verticals", "packs/emissions")


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def inventory(directory, paths):
    return "".join(f"{digest(directory / path)}  {path}\n" for path in paths)


def fixture(root, target):
    # The map's audit binding must appear in the notice bytes: the gate
    # cross-checks the map's provenance claim against the delivered notice.
    audit_sha = "ab12cd34" * 8
    binary = root / target
    binary.write_bytes(b"synthetic inventory subject")
    (root / "recipe.json").write_text(json.dumps({"targets": [target + "=cmd/test"]}))
    (root / "THIRD-PARTY-NOTICES.md").write_text(
        "fixture notice\n\nAudit state: source_sha256=%s\n" % audit_sha)
    inv = root / "delivered-inventory"
    (inv / "sbom-normalized").mkdir(parents=True)
    (inv / "license-bundle/project").mkdir(parents=True)
    for name in ("asset-inventory.json", "cache-scan.json",
                 "license-bundle/license-bundle-manifest.json", "sbom-normalization-receipt.json",
                 "sbom-delivered-consolidated.spdx.json", "sbom-normalized/test.json"):
        (inv / name).write_text("{}")
    (inv / "license-bundle/project/LICENSE").write_text("fixture project license")
    (inv / "license-bundle/THIRD-PARTY-LICENSES-FULL.md").write_text("fixture")
    (inv / "coverage-report.json").write_text('{"ok": true}')
    map_doc = {"ok": True,
               "metadata": {"notice_provenance_ok": True,
                            "audit_source_sha256": audit_sha},
               "families": {"go": {"audit_missing": [], "packages": []}}}
    (inv / "runtime-dependency-map.json").write_text(json.dumps(map_doc))
    (inv / "sbom-handoff.json").write_text(json.dumps({
        # The assembler binds the normalized set through the handoff's
        # sbom_subjects list (the receipt subjects, assemble_bundle.sh): every
        # sbom-normalized/ byte must be listed there with its digest — coverage
        # in SHA256SUMS-FULL alone does not admit a produced file.
        "sbom_subjects": [{"subject": target, "kind": "binary",
                           "reference": str(binary),
                           "subject_sha256": digest(binary),
                           "sbom_spdx_normalized": "sbom-normalized/test.json",
                           "sbom_spdx_normalized_sha256": digest(inv / "sbom-normalized/test.json")}],
        "consolidated_spdx_sha256": digest(inv / "sbom-delivered-consolidated.spdx.json"),
        "dependency_map": {"path": "delivered-inventory/runtime-dependency-map.json",
                           "sha256": digest(inv / "runtime-dependency-map.json"),
                           "audit_source_sha256": audit_sha,
                           "notice_provenance_ok": True},
        "license_bundle": {"root": "license-bundle",
                           "manifest_sha256": digest(inv / "license-bundle/license-bundle-manifest.json"),
                           "full_doc": "license-bundle/THIRD-PARTY-LICENSES-FULL.md",
                           "full_doc_sha256": digest(inv / "license-bundle/THIRD-PARTY-LICENSES-FULL.md"),
                           "files": [{"path": "project/LICENSE",
                                      "sha256": digest(inv / "license-bundle/project/LICENSE")}]},
    }))
    subject = {"kind": "binary", "reference": str(binary), "subject": target, "subject_sha256": digest(binary)}
    for sbom in ("sbom_spdx", "sbom_cdx"):
        subject[sbom] = "sbom-normalized/test.json"
        subject[sbom + "_sha256"] = digest(inv / subject[sbom])
    (inv / "SBOM-SUBJECTS.json").write_text(json.dumps({
        "metadata": {"generator": "syft", "buildinfo_is_full_sbom": False,
                     "source_only_scan_is_layer_proof": False,
                     "generator_pin_digest_verified": "binary-sha256"},
        "subjects": [subject],
    }))


class DistributionTest(unittest.TestCase):
    def check(self, root, target, profiles, excluded=None):
        (root / "SHA256SUMS").write_text(inventory(root, [target, *profiles]))
        files = sorted(p.relative_to(root) for p in root.rglob("*") if p.is_file()
                       and p.name not in ("SHA256SUMS-FULL", "sbom-handoff.json"))
        files = [str(p) for p in files if str(p) != excluded]
        (root / "SHA256SUMS-FULL").write_text(inventory(root, files))
        return subprocess.run(
            ["bash", str(GATE), "--release-dir", str(root)], cwd=root.parent,
            env={"PATH": os.defpath}, capture_output=True, text=True, timeout=10,
        )

    def test_distribution_requires_regular_inventory_bound_profiles(self):
        for name in ("yabanin", "yabanin-gateway"):
            with self.subTest(target=name), tempfile.TemporaryDirectory() as base:
                root = Path(base) / "release"
                (root / "packs").mkdir(parents=True)
                for directory in PACK_DIRECTORIES:
                    (root / directory).mkdir()
                fixture(root, name)
                for path in PROFILES:
                    shutil.copyfile(ROOT / path, root / path)
                good = self.check(root, name, PROFILES)
                self.assertEqual(good.returncode, 0, good)
                self.assertIn("gate: GREEN", good.stdout)
                for path in PROFILES:
                    with self.subTest(profile=path):
                        self.refused(self.check(root, name, PROFILES, excluded=path), path)
                        remaining = [p for p in PROFILES if p != path]
                        self.refused(self.check(root, name, remaining), path)
                        self.refused(self.check(root, name, [*PROFILES, path]), path)
                        (root / path).write_bytes(b"{}")
                        self.refused(self.check(root, name, PROFILES),
                                     "expected a pinned profile and one matching SHA256SUMS entry: " + path)
                        (root / path).unlink()
                        self.refused(self.check(root, name, remaining), path)
                        (root / path).symlink_to(ROOT / path)
                        self.refused(self.check(root, name, PROFILES), path)
                        (root / path).unlink()
                        shutil.copyfile(ROOT / path, root / path)

    def test_linked_directory_is_rejected_even_when_all_files_match(self):
        for directory in PACK_DIRECTORIES:
            with self.subTest(directory=directory), tempfile.TemporaryDirectory() as base:
                root = Path(base) / "release"
                (root / "packs").mkdir(parents=True)
                fixture(root, "yabanin")
                (root / directory).symlink_to(ROOT / directory, target_is_directory=True)
                for path in PROFILES:
                    if not path.startswith(directory + "/"):
                        (root / path).parent.mkdir(exist_ok=True)
                        shutil.copyfile(ROOT / path, root / path)
                self.refused(self.check(root, "yabanin", PROFILES), "linked gateway pack directory: " + directory)

    def refused(self, result, path):
        self.assertEqual(result.returncode, 1, result)
        self.assertIn(path, result.stdout)


if __name__ == "__main__":
    unittest.main()
