# SPDX-License-Identifier: Apache-2.0
"""Check the offline verifier's standalone gateway inventory contract."""
import hashlib
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path


REPO = Path(__file__).resolve().parents[3]
VERIFIER = REPO / "scripts/release/airgap-verify.sh"
BINARIES = ("yabanin", "yabanin-gateway")
PROFILES = tuple(f"packs/residency/{name}.json" for name in (
    "sg_pdpa_mas", "in_dpdp_rbi", "id_pdp", "jp_appi",
)) + tuple(f"packs/verticals/{name}.json" for name in (
    "carbon_brsr", "defense_itar", "education_ferpa", "finance_rbi",
    "halal_bpjph", "healthcare_phi", "legal_privilege",
)) + ("packs/emissions/emission_factors_synthetic.json",)
PACK_DIRECTORIES = ("packs", "packs/residency", "packs/verticals", "packs/emissions")


class ResidencyRelease(unittest.TestCase):
    def _artifacts(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name) / "artifacts"
        root.mkdir()
        return root

    def _standalone(self, binary="yabanin"):
        root = self._artifacts()
        sentinel = root / binary
        sentinel.write_bytes(b"#!/bin/sh\nexit 99\n")
        sentinel.chmod(0o755)
        (root / "packs").mkdir(parents=True)
        for directory in PACK_DIRECTORIES[1:]:
            (root / directory).mkdir()
        for path in PROFILES:
            shutil.copyfile(REPO / path, root / path)
        return root, (binary, *PROFILES)

    def _verify(self, root, inventory):
        lines = []
        for path in sorted(inventory):
            digest = hashlib.sha256((root / path).read_bytes()).hexdigest()
            lines.append(f"{digest}  {path}\n")
        (root / "SHA256SUMS").write_text("".join(lines), encoding="ascii")
        return self._run_verifier(root)

    def _run_verifier(self, root):
        return subprocess.run(
            ["/bin/bash", str(VERIFIER), "--artifacts", str(root)],
            cwd=root.parent,
            env={"PATH": os.defpath, "LC_ALL": "C"},
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=10,
        )

    def _assert_refused(self, root, inventory):
        result = self._verify(root, inventory)
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertRegex(result.stdout, r"(?im)^FAIL[ \t]+[^\n]*\bresidency\b")

    def _link_outside_artifacts(self, root, path):
        original = root / path
        target = root.parent / "linked-target"
        original.rename(target)
        original.symlink_to(target, target_is_directory=target.is_dir())

    def test_valid_standalone_inventories(self):
        for binary in BINARIES:
            with self.subTest(binary=binary):
                result = self._verify(*self._standalone(binary))
                self.assertEqual(result.returncode, 0, result.stdout)

    def test_missing_checksum_entry(self):
        root, inventory = self._standalone()
        for path in PROFILES:
            with self.subTest(path=path):
                self._assert_refused(root, [entry for entry in inventory if entry != path])

    def test_regenerated_manifest_cannot_authorize_a_changed_profile(self):
        for path in PROFILES:
            with self.subTest(path=path):
                root, inventory = self._standalone()
                (root / path).write_bytes(b"{}")
                self._assert_refused(root, inventory)

    def test_missing_file_also_omitted_from_inventory(self):
        for path in PROFILES:
            with self.subTest(path=path):
                root, inventory = self._standalone()
                (root / path).unlink()
                self._assert_refused(root, [entry for entry in inventory if entry != path])

    def test_duplicate_checksum_entry(self):
        root, inventory = self._standalone()
        for path in PROFILES:
            with self.subTest(path=path):
                self._assert_refused(root, (*inventory, path))

    def test_gateway_must_be_bound_once(self):
        for binary in BINARIES:
            with self.subTest(binary=binary):
                root, inventory = self._standalone(binary)
                self._assert_refused(root, inventory[1:])
                self._assert_refused(root, (*inventory, binary))
                self._link_outside_artifacts(root, binary)
                self._assert_refused(root, inventory)

    def test_checksum_for_another_filename_cannot_cover_a_profile(self):
        root, inventory = self._standalone()
        for path in PROFILES:
            with self.subTest(path=path):
                other = path + " "
                shutil.copyfile(root / path, root / other)
                self._assert_refused(root, [other if entry == path else entry for entry in inventory])

    def test_symlink_directories(self):
        for directory in PACK_DIRECTORIES:
            with self.subTest(directory=directory):
                root, inventory = self._standalone()
                self._link_outside_artifacts(root, directory)
                self._assert_refused(root, inventory)

    def test_symlink_profile(self):
        for path in PROFILES:
            with self.subTest(path=path):
                root, inventory = self._standalone()
                self._link_outside_artifacts(root, path)
                self._assert_refused(root, inventory)

    def test_nonregular_profile_is_rejected_before_hashing(self):
        root, inventory = self._standalone()
        self.assertEqual(self._verify(root, inventory).returncode, 0)
        path = root / PROFILES[0]
        path.unlink()
        os.mkfifo(path)
        result = self._run_verifier(root)
        self.assertEqual(result.returncode, 1, result.stdout)
        self.assertRegex(result.stdout, r"(?m)^FAIL +residency ")

    def test_missing_all_packs(self):
        for binary in BINARIES:
            with self.subTest(binary=binary):
                root, _ = self._standalone(binary)
                shutil.rmtree(root / "packs")
                self._assert_refused(root, (binary,))

    def test_image_only_inventory(self):
        root = self._artifacts()
        image = "yabanin-image.tar"
        (root / image).write_bytes(b"opaque image payload\n")
        result = self._verify(root, (image,))
        self.assertEqual(result.returncode, 0, result.stdout)


if __name__ == "__main__":
    unittest.main()
