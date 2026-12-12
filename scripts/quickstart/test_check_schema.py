"""Exercise the actual quickstart entry point against disposable copies of both SQL trees."""
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


class SchemaPreflight(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        source = Path(__file__).resolve().parents[2]
        for directory in ("migrations", "pkg/migrate/migrations"):
            shutil.copytree(source / directory, self.root / directory)
        scripts = self.root / "scripts/quickstart"
        scripts.mkdir(parents=True)
        for script in ("regression.sh", "check_schema.py"):
            shutil.copy(source / "scripts/quickstart" / script, scripts)
        self.embedded = self.root / "pkg/migrate/migrations"

    def check(self, reason=None):
        result = subprocess.run(["bash", "scripts/quickstart/regression.sh", "--check-schema-only"],
                                cwd=self.root, text=True, capture_output=True, timeout=10)
        if reason:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(reason, result.stderr)
        else:
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn("Schema preflight passed for pinned head 39", result.stdout)

    def test_checked_in_contract(self):
        self.check()

    def test_missing_down(self):
        next(self.embedded.glob("0039_*.down.sql")).unlink()
        self.check("migration set differs")

    def test_both_trees_missing_last_version(self):
        for tree in (self.root / "migrations", self.embedded):
            for path in tree.glob("0039_*.sql"):
                path.unlink()
        self.check("migration set differs")

    def test_reserved_and_extra_version(self):
        for version in ("0023", "0040"):
            with self.subTest(version=version):
                extra = self.embedded / f"{version}_extra.up.sql"
                extra.touch()
                self.check("migration set differs")
                extra.unlink()

    def test_changed_mirror(self):
        next(self.embedded.glob("0001_*.up.sql")).write_bytes(b"SELECT 1;")
        self.check("migration mirror mismatch")

    def test_duplicate(self):
        (self.embedded / "0039_other.up.sql").touch()
        self.check("duplicate migration")

    def test_renamed_down(self):
        source = self.root / "migrations"
        next(source.glob("0039_*.down.sql")).rename(source / "0039_wrong.down.sql")
        self.check("unpaired migration")
