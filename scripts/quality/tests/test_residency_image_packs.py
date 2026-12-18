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
STAGER = REPO / "scripts/release/stage-residency-packs.sh"
PACK_DIR = Path("packs/residency")
PACK_DIGESTS = {
    "sg_pdpa_mas.json": "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b",
    "in_dpdp_rbi.json": "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076",
    "id_pdp.json": "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac",
    "jp_appi.json": "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e",
}
EPOCH = 1700000000


class ResidencyImagePacks(unittest.TestCase):
    def _fixture(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        cwd = Path(temp.name)
        source = cwd / PACK_DIR
        source.mkdir(parents=True)
        for name, digest in PACK_DIGESTS.items():
            copy = source / name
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
        (source / "extra.json").write_bytes(b"{}\n")
        originals = {}
        for name in PACK_DIGESTS:
            asset = source / name
            originals[name] = asset.read_bytes()
            asset.chmod(0o600)
            os.utime(asset, (EPOCH - 1, EPOCH - 1))
        for directory in (source.parent, source):
            directory.chmod(0o700)
            os.utime(directory, (EPOCH - 1, EPOCH - 1))

        result = self._stage(output)
        self.assertEqual(result.returncode, 0, result)
        packs = output / "packs"
        staged = output / PACK_DIR
        self.assertEqual(set(output.iterdir()), {packs})
        self._assert_metadata(packs, stat.S_IFDIR | 0o755)
        self.assertEqual(set(packs.iterdir()), {staged})
        self._assert_metadata(staged, stat.S_IFDIR | 0o755)
        self.assertEqual({path.name for path in staged.iterdir()}, set(PACK_DIGESTS))
        for name, original in originals.items():
            self._assert_metadata(staged / name, stat.S_IFREG | 0o644)
            self.assertEqual((staged / name).read_bytes(), original, name)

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
                    target = output.parent / name
                    asset.rename(target)
                    asset.symlink_to(target)

                result = self._stage(output)
                self.assertGreater(result.returncode, 0, result)

    def test_refuses_linked_source_directories(self):
        for directory in ("packs", "packs/residency"):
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
        stage = "&& sh scripts/release/stage-residency-packs.sh /payload/app &&"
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
        stage = "RUN mkdir /residency-root && sh scripts/release/stage-residency-packs.sh /residency-root"
        self.assertIn(stage, builder)
        self.assertEqual([s for s in runtime if s.startswith("COPY ")],
                         ["COPY --from=builder /out/yabanin /yabanin", "COPY --from=builder /residency-root/ /"])
        self.assertIn("USER 65532:65532", runtime)
        self.assertIn('ENTRYPOINT ["/yabanin"]', runtime)

    def test_context_limits_local_packs(self):
        rules = (REPO / ".dockerignore").read_text().splitlines()
        self.assertEqual([line for line in rules if line.lstrip("!").startswith("packs/")],
                         ["packs/*", "!packs/residency", "packs/residency/*",
                          *("!packs/residency/" + name for name in PACK_DIGESTS)])


if __name__ == "__main__":
    unittest.main()
