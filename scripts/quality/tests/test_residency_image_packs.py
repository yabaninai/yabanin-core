# SPDX-License-Identifier: Apache-2.0
"""Offline staging checks for both gateway image recipes."""
import hashlib
import os
import shutil
import stat
import subprocess
import tempfile
import unittest
from itertools import product
from pathlib import Path


REPO = Path(__file__).resolve().parents[3]
STAGER = REPO / "scripts/release/stage-gateway-packs.sh"
PACK_DIR = Path("packs")
PACK_DIGESTS = {
    "residency/sg_pdpa_mas.json": "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b",
    "residency/in_dpdp_rbi.json": "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076",
    "residency/id_pdp.json": "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac",
    "residency/jp_appi.json": "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e",
    "verticals/carbon_brsr.json": "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012",
    "verticals/defense_itar.json": "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29",
    "verticals/education_ferpa.json": "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612",
    "verticals/finance_rbi.json": "08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f",
    "verticals/halal_bpjph.json": "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3",
    "verticals/healthcare_phi.json": "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767",
    "verticals/legal_privilege.json": "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424",
    "emissions/emission_factors_synthetic.json": "098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99",
}
EPOCH = 1700000000
PACK_DIRECTORIES = ("residency", "verticals", "emissions")


class ResidencyImagePacks(unittest.TestCase):
    def _fixture(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        cwd = Path(temp.name)
        source = cwd / PACK_DIR
        source.mkdir(parents=True)
        for name, digest in PACK_DIGESTS.items():
            copy = source / name
            copy.parent.mkdir(exist_ok=True)
            shutil.copyfile(REPO / PACK_DIR / name, copy)
            self.assertEqual(hashlib.sha256(copy.read_bytes()).hexdigest(), digest, name)
        output = cwd / "output"
        output.mkdir()
        return source, output

    def _stage(self, output):
        self.assertTrue(STAGER.is_file(), f"Missing staging helper: {STAGER}")
        return subprocess.run(
            ["/bin/sh", str(STAGER), str(output)],
            cwd=output.parent,
            env={"PATH": os.defpath, "SOURCE_DATE_EPOCH": str(EPOCH)},
            umask=0o077,
            capture_output=True,
            text=True,
            timeout=10,
        )

    def _assert_metadata(self, path, mode):
        metadata = path.lstat()
        self.assertEqual(metadata.st_mode, mode, path)
        self.assertEqual((metadata.st_uid, metadata.st_gid), (os.geteuid(), os.getegid()))
        self.assertEqual(metadata.st_mtime_ns, EPOCH * 1_000_000_000, path)

    def test_stages_only_pinned_files(self):
        source, output = self._fixture()
        originals = {}
        for name in PACK_DIGESTS:
            asset = source / name
            originals[name] = asset.read_bytes()
            asset.chmod(0o600)
            os.utime(asset, (EPOCH - 1, EPOCH - 1))
        for directory in (source, *(source / name for name in PACK_DIRECTORIES)):
            (directory / "extra.json").write_bytes(b"{}\n")
            directory.chmod(0o700)
            os.utime(directory, (EPOCH - 1, EPOCH - 1))

        result = self._stage(output)
        self.assertEqual(result.returncode, 0, result)
        packs = output / "packs"
        self.assertEqual(set(output.iterdir()), {packs})
        self._assert_metadata(packs, stat.S_IFDIR | 0o755)
        self.assertEqual(set(packs.iterdir()), {packs / name for name in PACK_DIRECTORIES})
        for directory in packs.iterdir():
            self._assert_metadata(directory, stat.S_IFDIR | 0o755)
        self.assertEqual({str(p.relative_to(packs)) for p in packs.glob("*/*")}, set(PACK_DIGESTS))
        for name, original in originals.items():
            self._assert_metadata(packs / name, stat.S_IFREG | 0o644)
            self.assertEqual((packs / name).read_bytes(), original, name)

    def test_refuses_bad_sources(self):
        for name, fault in product(PACK_DIGESTS, ("absent", "tampered", "symlink")):
            with self.subTest(name=name, fault=fault):
                source, output = self._fixture()
                asset = source / name
                if fault == "absent":
                    asset.unlink()
                elif fault == "tampered":
                    asset.write_bytes(asset.read_bytes() + b"\n")
                else:
                    target = output.parent / asset.name
                    asset.rename(target)
                    asset.symlink_to(target)

                result = self._stage(output)
                self.assertGreater(result.returncode, 0, result)
                self.assertIn(name, result.stdout + result.stderr)

    def test_refuses_linked_source_directories(self):
        for directory in ("packs", *("packs/" + name for name in PACK_DIRECTORIES)):
            with self.subTest(directory=directory):
                _, output = self._fixture()
                original = output.parent / directory
                moved = output.parent / "other"
                original.rename(moved)
                original.symlink_to(moved, target_is_directory=True)
                self.assertGreater(self._stage(output).returncode, 0)

    def test_refuses_existing_packs(self):
        _, output = self._fixture()
        packs = output / "packs"
        packs.mkdir()

        result = self._stage(output)
        self.assertGreater(result.returncode, 0, result)
        self.assertEqual(list(packs.iterdir()), [])


class ResidencyImageRecipes(unittest.TestCase):
    def stages(self, name):
        recipe = (REPO / name).read_text().replace("\\\n", " ")
        steps = [" ".join(line.split()) for line in recipe.splitlines()
                 if line.strip() and not line.lstrip().startswith("#")]
        builder, runtime = (i for i, step in enumerate(steps) if step.startswith("FROM "))
        self.assertIn("COPY . .", steps[builder:runtime])
        self.assertIn("ARG SOURCE_DATE_EPOCH", steps[builder:runtime])
        return steps[builder:runtime], steps[runtime:]

    def test_standard_payload(self):
        builder, runtime = self.stages("Dockerfile")
        payload, = (step for step in builder if "tar -C /payload " in step)
        stage = "&& sh scripts/release/stage-gateway-packs.sh /payload/app &&"
        self.assertIn(stage, payload)
        self.assertLess(payload.index(stage), payload.index("tar -C /payload -cf /payload.tar app usr"))
        self.assertEqual([s for s in runtime if s.startswith("COPY ")],
                         ["COPY --from=builder /payload.tar /payload.tar"])
        install, = (step for step in runtime if step.startswith("RUN tar -C / -xf /payload.tar "))
        self.assertIn("&& chown -R yabanin:yabanin /app &&", install)
        self.assertIn("USER yabanin", runtime)
        self.assertIn('ENTRYPOINT ["/app/yabanin"]', runtime)

    def test_hardened_payload(self):
        builder, runtime = self.stages("Dockerfile.hardened")
        stage = "RUN mkdir /gateway-root && sh scripts/release/stage-gateway-packs.sh /gateway-root"
        self.assertIn(stage, builder)
        self.assertEqual([s for s in runtime if s.startswith("COPY ")],
                         ["COPY --from=builder /out/yabanin /yabanin", "COPY --from=builder /gateway-root/ /"])
        self.assertIn("USER 65532:65532", runtime)
        self.assertIn('ENTRYPOINT ["/yabanin"]', runtime)

    def test_context_limits_local_packs(self):
        rules = (REPO / ".dockerignore").read_text().splitlines()
        expected = ["packs/*"]
        for directory in PACK_DIRECTORIES:
            expected.extend([f"!packs/{directory}", f"packs/{directory}/*"])
            expected.extend("!packs/" + name for name in PACK_DIGESTS if name.startswith(directory + "/"))
        self.assertEqual([line for line in rules if line.lstrip("!").startswith("packs/")], expected)


if __name__ == "__main__":
    unittest.main()
