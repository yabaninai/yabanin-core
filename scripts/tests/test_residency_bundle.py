# SPDX-License-Identifier: Apache-2.0

import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]
SCRIPT = "scripts/residency_bundle.py"
AUDIT_DIST = "scripts/release/audit-dist.sh"
INDONESIA = "packs/residency/id_pdp.json"
INDIA = "packs/residency/in_dpdp_rbi.json"
JAPAN = "packs/residency/jp_appi.json"
SINGAPORE = "packs/residency/sg_pdpa_mas.json"
PACK_PINS = {
    INDONESIA: "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac",
    INDIA: "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076",
    JAPAN: "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e",
    SINGAPORE: "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b",
}
INPUTS = ("LICENSE", "NOTICE", *PACK_PINS)
VERTICAL_PINS = {
    "packs/verticals/carbon_brsr.json": "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012",
    "packs/verticals/defense_itar.json": "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29",
    "packs/verticals/education_ferpa.json": "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612",
    "packs/verticals/finance_rbi.json": "08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f",
    "packs/verticals/halal_bpjph.json": "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3",
    "packs/verticals/healthcare_phi.json": "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767",
    "packs/verticals/legal_privilege.json": "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424",
}
EMISSION_PINS = {
    "packs/emissions/emission_factors_synthetic.json": "098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99",
}
INSTALLED_PINS = {**VERTICAL_PINS, **EMISSION_PINS}


class ResidencyBundleTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="residency-bundle-")
        self.addCleanup(temporary.cleanup)
        self.workspace = Path(temporary.name).resolve()
        caller = self.workspace / "caller"
        caller.mkdir()
        self.output = caller / "bundle.tar"
        self.repo = self.copy_repo("source")

    def copy_repo(self, name):
        repo = self.workspace / name
        for relative in (*INPUTS, *INSTALLED_PINS, SCRIPT):
            target = repo / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(ROOT / relative, target)
        return repo

    def run_bundle(self, repo, output):
        return subprocess.run(
            [sys.executable, str(repo / SCRIPT), output.name],
            cwd=output.parent,
            capture_output=True,
            timeout=15,
        )

    def assert_rejected_without_output(self):
        result = self.run_bundle(self.repo, self.output)
        self.assertGreater(result.returncode, 0, result)
        self.assertFalse(os.path.lexists(self.output))

    def stage(self):
        return subprocess.run(
            [sys.executable, str(self.repo / SCRIPT), "--stage", "."],
            cwd=self.output.parent, capture_output=True, timeout=15,
        )

    def test_clean_and_repeated_release_staging(self):
        release = self.output.parent
        (release / "yabanin").write_bytes(b"sentinel")
        for _ in range(2):
            result = self.stage()
            self.assertEqual(result.returncode, 0, result.stderr)
            files = {str(p.relative_to(release)) for p in release.rglob("*") if p.is_file()}
            self.assertEqual(files, {"yabanin", *PACK_PINS, *INSTALLED_PINS})
            self.assertEqual((release / "yabanin").read_bytes(), b"sentinel")
            for relative, pin in {**PACK_PINS, **INSTALLED_PINS}.items():
                path = release / relative
                self.assertEqual(hashlib.sha256(path.read_bytes()).hexdigest(), pin)
                self.assertEqual(path.stat().st_mode & 0o777, 0o644)

    def test_release_checksums_cover_all_staged_profiles(self):
        self.assertEqual(self.stage().returncode, 0)
        release = self.output.parent
        for binary in ("yabanin", "yabanin-gateway"):
            (release / binary).write_bytes(b"fixture")
        lines = (ROOT / "scripts/release/release-artifacts.sh").read_text().splitlines()
        command, = (line for line in lines if line.startswith('(cd "$RELEASE_DIR" && shasum -a 256 yabanin '))
        subprocess.run(["bash", "-ec", command], cwd=self.workspace, check=True, capture_output=True,
                       env={"PATH": os.defpath, "RELEASE_DIR": str(release), "LC_ALL": "C"}, timeout=10)
        records = (release / "SHA256SUMS").read_text().splitlines()
        for name, pin in {**PACK_PINS, **INSTALLED_PINS}.items():
            self.assertEqual([line for line in records if line.endswith(name)], [f"{pin}  {name}"])

    def test_verticals_and_emissions_required_only_for_installation(self):
        for relative in INSTALLED_PINS:
            source = self.repo / relative
            original = source.read_bytes()
            source.write_bytes(original + b" ")
            self.assertEqual(self.stage().returncode, 1)
            source.unlink()
            self.assertEqual(self.stage().returncode, 1)
            self.assertFalse((self.output.parent / "packs").exists())
            source.write_bytes(original)
        for folder in ("verticals", "emissions"):
            shutil.rmtree(self.repo / "packs" / folder)
        self.assertEqual(self.run_bundle(self.repo, self.output).returncode, 0)

    def test_audit_distribution_binds_binaries_and_pinned_companion(self):
        script = self.repo / AUDIT_DIST
        script.parent.mkdir()
        shutil.copyfile(ROOT / AUDIT_DIST, script)
        fake_tools = self.workspace / "tools"
        fake_tools.mkdir()
        go = fake_tools / "go"
        go.write_text('#!/bin/sh\nset -eu\nwhile [ "$1" != -o ]; do shift; done\nprintf "%s" fixture > "$2"\n')
        go.chmod(0o755)
        dist = self.repo / "dist"
        dist.mkdir()
        (dist / "yb-stale").write_bytes(b"not from this build")
        result = subprocess.run(["bash", str(script)], cwd=self.repo, capture_output=True, text=True,
                                env={"PATH": f"{fake_tools}:{os.defpath}", "LC_ALL": "C",
                                     "AUDIT_DIST_PLATFORMS": "linux/amd64 darwin/arm64 linux/amd64"}, timeout=15)
        self.assertEqual(result.returncode, 0, result.stderr)
        digest = hashlib.sha256(b"fixture").hexdigest()
        notices = {name: hashlib.sha256((ROOT / name).read_bytes()).hexdigest() for name in ("LICENSE", "NOTICE")}
        expected = {**PACK_PINS, **INSTALLED_PINS, **notices,
                    "yb-dev-linux-amd64": digest, "yb-dev-darwin-arm64": digest}
        self.assertCountEqual((dist / "SHA256SUMS").read_text().splitlines(),
                              [f"{pin}  {name}" for name, pin in expected.items()])
        subprocess.run(["shasum", "-a", "256", "-c", "SHA256SUMS"], cwd=dist, check=True,
                       capture_output=True, timeout=10)

    def test_stage_never_repairs_a_modified_or_incomplete_installation(self):
        self.assertEqual(self.stage().returncode, 0)
        for relative in INSTALLED_PINS:
            with self.subTest(profile=relative):
                installed = self.output.parent / relative
                source = self.repo / relative
                installed.unlink()
                self.assertEqual(self.stage().returncode, 1)
                self.assertFalse(installed.exists())
                installed.symlink_to(source)
                self.assertEqual(self.stage().returncode, 1)
                self.assertTrue(installed.is_symlink())
                installed.unlink()
                installed.write_bytes(b"custom")
                self.assertEqual(self.stage().returncode, 1)
                self.assertEqual(installed.read_bytes(), b"custom")
                shutil.copyfile(source, installed)
        self.assertEqual(self.stage().returncode, 0)

    def test_stage_preserves_an_empty_destination(self):
        destination = self.output.parent / "packs"
        destination.mkdir(mode=0o700)
        before = destination.stat()
        self.assertEqual(self.stage().returncode, 1)
        self.assertEqual(destination.stat().st_ino, before.st_ino)
        self.assertEqual(destination.stat().st_mode, before.st_mode)
        self.assertEqual(list(destination.iterdir()), [])

    def test_stage_preserves_unexpected_destination_files(self):
        self.assertEqual(self.stage().returncode, 0)
        profile = self.output.parent / INDIA
        extra = profile.with_name("private.json")
        extra.write_bytes(b"keep")
        self.assertEqual(self.stage().returncode, 1)
        self.assertEqual(extra.read_bytes(), b"keep")
        extra.unlink()
        profile.write_bytes(b"custom")
        self.assertEqual(self.stage().returncode, 1)
        self.assertEqual(profile.read_bytes(), b"custom")

    def test_stage_rejects_existing_links_even_with_correct_bytes(self):
        destination = self.output.parent / "packs"
        destination.symlink_to(self.repo / "packs", target_is_directory=True)
        self.assertEqual(self.stage().returncode, 1)
        self.assertTrue(destination.is_symlink())

    def test_bad_source_leaves_no_staged_files(self):
        (self.repo / JAPAN).write_bytes(b"{}")
        self.assertEqual(self.stage().returncode, 1)
        self.assertFalse((self.output.parent / "packs").exists())

    def test_exact_ustar_contents_and_digests(self):
        expected = {name: (ROOT / name).read_bytes() for name in INPUTS}
        digests = {name: hashlib.sha256(data).hexdigest() for name, data in expected.items()}
        self.assertEqual({name: digests[name] for name in PACK_PINS}, PACK_PINS)
        expected["SHA256SUMS"] = "".join(
            f"{digests[name]}  {name}\n" for name in INPUTS
        ).encode("ascii")

        result = self.run_bundle(self.repo, self.output)
        self.assertEqual(result.returncode, 0, result.stderr)
        raw = self.output.read_bytes()
        with tarfile.open(self.output, "r:") as archive:
            members = archive.getmembers()
            self.assertEqual([member.name for member in members], [*INPUTS, "SHA256SUMS"])
            offset = 0
            for member in members:
                self.assertTrue(member.isfile(), member.name)
                self.assertEqual(member.offset, offset, member.name)
                self.assertEqual(raw[offset + 257 : offset + 265], b"ustar\x0000", member.name)
                self.assertEqual(member.offset_data, offset + 512, member.name)
                self.assertEqual(
                    (member.mode, member.uid, member.gid, member.mtime), (0o644, 0, 0, 0), member.name
                )
                self.assertEqual((member.uname, member.gname), ("", ""), member.name)
                with archive.extractfile(member) as payload:
                    self.assertEqual(payload.read(), expected[member.name], member.name)
                offset += (1 + (member.size + 511) // 512) * 512
        self.assertGreaterEqual(len(raw), offset + 1024)
        self.assertFalse(raw[offset:].strip(b"\0"))

    def test_reproducible_across_input_paths_mtimes_and_modes(self):
        other = self.copy_repo("relocated")
        for name in INPUTS:
            (self.repo / name).chmod(0o644)
            (other / name).chmod(0o600)
            os.utime(self.repo / name, (1_000_000_000, 1_000_000_000))
            os.utime(other / name, (1_700_000_000, 1_700_000_000))

        alternate_output = self.workspace / "alternate.tar"
        first = self.run_bundle(self.repo, self.output)
        self.assertEqual(first.returncode, 0, first.stderr)
        second = self.run_bundle(other, alternate_output)
        self.assertEqual(second.returncode, 0, second.stderr)
        self.assertEqual(self.output.read_bytes(), alternate_output.read_bytes())

    def test_rejects_missing_input(self):
        (self.repo / "NOTICE").unlink()
        self.assert_rejected_without_output()

    def test_rejects_directory_in_place_of_input(self):
        notice = self.repo / "NOTICE"
        notice.unlink()
        notice.mkdir()
        self.assert_rejected_without_output()

    def test_rejects_changed_pack_bytes(self):
        for name in PACK_PINS:
            with self.subTest(pack=name):
                pack = self.repo / name
                original = pack.read_bytes()
                pack.write_bytes(original + b"\n")
                try:
                    self.assert_rejected_without_output()
                finally:
                    pack.write_bytes(original)

    def test_rejects_empty_and_oversized_input(self):
        for size in (0, 65_537):
            with self.subTest(size=size):
                (self.repo / "NOTICE").write_bytes(b"x" * size)
                self.assert_rejected_without_output()

    def test_rejects_payload_symlink(self):
        pack = self.repo / INDIA
        target = pack.with_suffix(".copy")
        pack.rename(target)
        pack.symlink_to(target.name)
        self.assert_rejected_without_output()

    def test_rejects_nested_parent_symlink(self):
        parent = (self.repo / SINGAPORE).parent
        target = parent.with_name("real-residency")
        parent.rename(target)
        parent.symlink_to(target.name, target_is_directory=True)
        self.assert_rejected_without_output()

    def test_rejects_top_level_parent_symlink(self):
        parent = self.repo / "packs"
        target = parent.with_name("real-packs")
        parent.rename(target)
        parent.symlink_to(target.name, target_is_directory=True)
        self.assert_rejected_without_output()

    def test_rejects_dangling_destination(self):
        target = self.output.with_name("absent")
        self.output.symlink_to(target.name)
        result = self.run_bundle(self.repo, self.output)
        self.assertGreater(result.returncode, 0, result)
        self.assertEqual(self.output.readlink(), Path(target.name))
        self.assertFalse(target.exists())

    def test_rejects_existing_output_without_overwriting(self):
        original = b"existing output\n"
        self.output.write_bytes(original)
        result = self.run_bundle(self.repo, self.output)
        self.assertGreater(result.returncode, 0, result)
        self.assertEqual(self.output.read_bytes(), original)


if __name__ == "__main__":
    unittest.main()
