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
}
EPOCH = 1700000000


class ResidencyImagePacks(unittest.TestCase):
    def _fixture(self):
        temp = tempfile.TemporaryDirectory(dir="/tmp")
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

    def test_refuses_existing_packs(self):
        _, output = self._fixture()
        packs = output / "packs"
        packs.mkdir()

        result = self._stage(output)
        self.assertGreater(result.returncode, 0, result)
        self.assertEqual(list(packs.iterdir()), [])


if __name__ == "__main__":
    unittest.main()
