import contextlib
import importlib.util
import io
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("secret_scan_harden", ROOT / "scripts/quality/secret_scan.py")
scanner = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(scanner)


class SecretScanTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.exceptions = self.root / "exceptions.yaml"

    def write_exceptions(self, content):
        self.exceptions.write_text(content)

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, text=True).strip()

    def init_repo(self):
        self.git("init", "-q")
        self.git("config", "user.name", "Secret Scan Test")
        self.git("config", "user.email", "secret-scan@example.invalid")
        (self.root / "base.txt").write_text("safe\n")
        self.git("add", ".")
        self.git("commit", "-qm", "base")
        return self.git("rev-parse", "HEAD")

    def invoke_main(self, args, findings, exception_path=None):
        output = io.StringIO()
        errors = io.StringIO()
        target = exception_path or self.exceptions
        with patch.object(scanner, "ROOT", self.root), \
                patch.object(scanner, "EXCEPTIONS", target), \
                patch.object(scanner, "diff_mode", return_value=findings), \
                patch.object(sys, "argv", ["secret_scan.py", *args]), \
                contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
            try:
                scanner.main()
            except SystemExit as exc:
                return exc.code, output.getvalue(), errors.getvalue()
        self.fail("main did not exit")

    def test_detection_and_redaction_in_human_and_json_output(self):
        token = "sk-" + "A" * 24
        finding = scanner.scan_text("config.txt", "credential=" + token)[0]
        for args in ([], ["--json"]):
            code, stdout, stderr = self.invoke_main(args, [finding])
            self.assertEqual(code, 1)
            self.assertNotIn(token, stdout + stderr)
            self.assertNotIn(token.encode(), (stdout + stderr).encode())
            self.assertIn("openai-key", stdout)

    def test_exceptions_match_only_exact_id_and_path(self):
        self.write_exceptions(
            "- id: 'openai-key'\n  path: \".gitleaks.toml\"\n  expires: '2027-11-12'\n"
            "  scanner: \"secret_scan\"\n")
        with patch.object(scanner, "EXCEPTIONS", self.exceptions):
            live, expired = scanner.load_exceptions()
        self.assertEqual(len(live), 1)
        self.assertEqual(expired, [])
        for path, rule in ((".gitleaks.toml", "openai-key"),
                           ("subdir/.gitleaks.toml", "openai-key"),
                           (".gitleaks.toml.bak", "openai-key"),
                           (".gitleaks.toml", "aws-access-key")):
            finding = {"path": path, "rule": rule, "line": 1, "name": "test"}
            code, stdout, _ = self.invoke_main([], [finding])
            self.assertEqual(code, 0 if path == ".gitleaks.toml" and rule == "openai-key" else 1)
            self.assertEqual("finding(s)" in stdout and "0 finding(s)" not in stdout,
                             not (path == ".gitleaks.toml" and rule == "openai-key"))

    def test_expired_exception_fails_with_finding(self):
        self.write_exceptions("- id: openai-key\n  path: .gitleaks.toml\n  expires: 2020-01-01\n")
        code, _, stderr = self.invoke_main([], [])
        self.assertEqual(code, 1)
        self.assertIn("EXPIRED EXCEPTION", stderr)

    def test_malformed_or_missing_expiry_fails_closed(self):
        for expiry in ("never", "TBD", "2026-02-30", "", None):
            value = "" if expiry is None else f"  expires: {expiry}\n"
            self.write_exceptions("- id: openai-key\n  path: .gitleaks.toml\n" + value)
            code, _, stderr = self.invoke_main([], [])
            self.assertEqual(code, 2)
            self.assertIn("scanner error", stderr)

    def test_missing_or_empty_exception_id_and_path_fail_closed(self):
        for entry in ("- path: .gitleaks.toml\n  expires: 2027-11-12\n",
                      "- id: ''\n  path: .gitleaks.toml\n  expires: 2027-11-12\n",
                      "- id: openai-key\n  expires: 2027-11-12\n",
                      "- id: openai-key\n  path: \"\"\n  expires: 2027-11-12\n"):
            self.write_exceptions(entry)
            code, _, stderr = self.invoke_main([], [])
            self.assertEqual(code, 2)
            self.assertIn("scanner error", stderr)

    def test_non_secret_scanner_entries_are_ignored(self):
        self.write_exceptions(
            "- id: license\n  path: package\n  expires: '2000-01-01'\n  scanner: license_check\n"
            "- id: audit\n  path: module\n  expires: \"never\"\n  scanner: dep_audit\n")
        with patch.object(scanner, "EXCEPTIONS", self.exceptions):
            self.assertEqual(scanner.load_exceptions(), ([], []))

    def test_exact_allowlist_does_not_allow_suffix_lookalikes(self):
        token = "sk-" + "B" * 24
        self.assertEqual(scanner.scan_text("./scripts/quality/secret_scan.py", token), [])
        for path in ("other/secret_scan.py", "scripts/quality/my_secret_scan.py"):
            self.assertEqual(scanner.scan_text(path, token)[0]["rule"], "openai-key")

    def test_diff_scans_staged_unstaged_untracked_and_ignores_deletions(self):
        self.init_repo()
        with patch.object(scanner, "ROOT", self.root):
            (self.root / "staged.txt").write_text("sk-" + "C" * 24 + "\n")
            self.git("add", "staged.txt")
            (self.root / "unstaged.txt").write_text("sk-" + "D" * 24 + "\n")
            (self.root / "untracked.txt").write_text("sk-" + "E" * 24 + "\n")
            paths = {item["path"] for item in scanner.diff_mode()}
            self.assertEqual(paths, {"staged.txt", "unstaged.txt", "untracked.txt"})
            (self.root / "deleted.txt").write_text("sk-" + "F" * 24 + "\n")
            self.git("add", "deleted.txt")
            self.git("commit", "-qm", "add secret")
            (self.root / "deleted.txt").unlink()
            self.assertNotIn("deleted.txt", {item["path"] for item in scanner.diff_mode()})

    def test_range_scans_added_commit_and_requires_base(self):
        base = self.init_repo()
        (self.root / "range.txt").write_text("sk-" + "G" * 24 + "\n")
        self.git("add", "range.txt")
        self.git("commit", "-qm", "added secret")
        with patch.object(scanner, "ROOT", self.root):
            code, _, stderr = self.invoke_main(["range", "--base", base], [])
            self.assertEqual(code, 1)
            self.assertNotIn("scanner error", stderr)
            code, _, stderr = self.invoke_main(["range"], [])
            self.assertEqual(code, 2)
            self.assertIn("requires --base", stderr)


if __name__ == "__main__":
    unittest.main()
