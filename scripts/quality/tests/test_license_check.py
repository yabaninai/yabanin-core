import contextlib
import datetime
import importlib.util
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location(
    "license_check", ROOT / "scripts/quality/license_check.py")
license_check = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(license_check)


class LicenseTextTests(unittest.TestCase):
    def test_forbidden_markers_override_permissive_text(self):
        markers = (
            "GNU GENERAL PUBLIC LICENSE", "GNU AFFERO GENERAL PUBLIC LICENSE",
            "GNU LESSER GENERAL PUBLIC LICENSE", "MOZILLA PUBLIC LICENSE",
            "SERVER SIDE PUBLIC LICENSE", "BUSINESS SOURCE LICENSE",
            "FUNCTIONAL SOURCE LICENSE", "REDIS SOURCE AVAILABLE LICENSE",
            "COMMONS CLAUSE", "COMMON DEVELOPMENT AND DISTRIBUTION LICENSE",
            "ECLIPSE PUBLIC LICENSE",
        )
        for marker in markers:
            with self.subTest(marker=marker):
                kind, label = license_check.classify_text(
                    f"Apache License 2.0\nMIT License\n{marker}")
                self.assertEqual(kind, "forbidden")
                self.assertTrue(label)

    def test_permissive_text_families_are_recognized(self):
        texts = (
            ("Apache License 2.0", "Apache"), ("MIT License", "MIT"),
            ("Redistribution and use in source and binary forms", "BSD"),
            ("ISC License", "ISC"), ("dedicated to the public domain", "PublicDomain"),
            ("PYTHON SOFTWARE FOUNDATION LICENSE", "PSF"),
            ("BOOST SOFTWARE LICENSE", "Boost"), ("zlib License", "zlib"),
            ("DO WHAT THE FUCK YOU WANT TO PUBLIC LICENSE", "WTFPL"),
        )
        for text, expected in texts:
            with self.subTest(text=text):
                self.assertEqual(license_check.classify_text(text), ("allowed", expected))

    def test_unknown_and_empty_license_text_fail_closed(self):
        for text in ("", "  \n", "All rights reserved"):
            with self.subTest(text=text):
                self.assertEqual(license_check.classify_text(text), ("unknown", ""))


class NpmLockTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name) / "package-lock.json"

    def write_lock(self, licenses):
        packages = {"": {"name": "fixture", "version": "1.0.0"}}
        for name, license_value in licenses:
            record = {"version": "1.2.3"}
            if license_value is not None:
                record["license"] = license_value
            packages[f"node_modules/{name}"] = record
        self.path.write_text(json.dumps({"lockfileVersion": 3, "packages": packages}))

    def test_allowed_single_and_compound_spdx_expressions(self):
        self.write_lock((("mit", "MIT"), ("apache", "Apache-2.0"),
                         ("either", "MIT OR Apache-2.0"), ("both", "MIT AND ISC")))
        findings, counts = license_check.scan_lock(self.path)
        self.assertEqual(findings, [])
        self.assertEqual(sum(counts.values()), 4)

    def test_rejected_spdx_and_metadata_expressions(self):
        invalid = ("GPL-3.0", "MIT AND GPL-3.0", "UNLICENSED",
                   "SEE LICENSE IN LICENSE", "*")
        self.write_lock(( (f"pkg{index}", value) for index, value in enumerate(invalid)))
        findings, _ = license_check.scan_lock(self.path)
        self.assertEqual(len(findings), len(invalid))
        self.assertTrue(all("not on permissive allowlist" in row["issue"]
                            for row in findings))

    def test_missing_license_is_finding_and_inventory_marks_it_review(self):
        self.write_lock((("no-license", None),))
        inventory = []
        findings, _ = license_check.scan_lock(self.path, inventory)
        self.assertEqual([row["issue"] for row in findings], ["missing license field"])
        self.assertEqual(inventory[0][2:4], ("review", "missing license field"))

    def test_malformed_json_raises_scanner_error(self):
        self.path.write_text('{"lockfileVersion": 3,')
        with self.assertRaises(license_check.ScannerError):
            license_check.scan_lock(self.path)


class ExceptionTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = Path(self.temp.name) / "exceptions.yaml"

    def test_live_expired_malformed_and_other_scanners(self):
        today = datetime.date.today()
        self.path.write_text(
            "exceptions:\n"
            "  - id: live\n    scanner: license_check\n    expires: "
            f"{(today + datetime.timedelta(days=2)).isoformat()}\n"
            "  - id: old\n    scanner: license_check\n    expires: 2000-01-01\n"
            "  - id: malformed\n    scanner: license_check\n    expires: never\n"
            "  - id: missing\n    scanner: license_check\n"
            "  - id: secret\n    scanner: secret_scan\n    expires: never\n"
            "  - id: dependency\n    scanner: dep_audit\n    expires: never\n")
        live, expired = license_check.license_exceptions(self.path)
        self.assertEqual([entry["id"] for entry in live], ["live"])
        self.assertEqual([entry["id"] for entry in expired],
                         ["old", "malformed", "missing"])

    def test_only_live_exact_scoped_exception_suppresses_missing_license(self):
        lock = Path(self.temp.name) / "package-lock.json"
        lock.write_text(json.dumps({"lockfileVersion": 3, "packages": {
            "": {}, "node_modules/fixture": {"version": "1.0.0"}}}))
        finding = license_check.scan_lock(lock)[0][0]
        live = [{"path": "node_modules/fixture", "scope": "package-lock.json",
                 "version": "1.0.0", "owner": "reviewer", "reason": "scoped review"}]
        result = run_cli(self.temp.name, [Path("package-lock.json")], (live, []), argv=[])
        self.assertEqual(result[0], 0)
        self.assertIn("SUPPRESSED (metadata exception)", result[1])
        self.assertEqual(finding["issue"], "missing license field")

    def test_exception_never_suppresses_forbidden_license(self):
        root = Path(self.temp.name)
        lock = root / "package-lock.json"
        lock.write_text(json.dumps({"lockfileVersion": 3, "packages": {
            "": {}, "node_modules/fixture": {"version": "1.0.0", "license": "GPL-3.0"}}}))
        exception = [{"path": "node_modules/fixture", "scope": "package-lock.json",
                      "version": "1.0.0", "owner": "reviewer", "reason": "review"}]
        code, output, _ = run_cli(root, [Path("package-lock.json")], (exception, []))
        self.assertEqual(code, 1)
        self.assertIn("not on permissive allowlist", output)
        self.assertNotIn("SUPPRESSED", output)


class FingerprintTests(unittest.TestCase):
    def test_source_fingerprint_is_deterministic_and_tracks_bytes_and_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "a").write_bytes(b"first")
            with patch.object(license_check, "ROOT", root):
                first = license_check.source_fingerprint([Path("a")])
                self.assertEqual(first, license_check.source_fingerprint([Path("a")]))
                (root / "a").write_bytes(b"changed")
                content_changed = license_check.source_fingerprint([Path("a")])
                (root / "b").write_bytes(b"changed")
                path_changed = license_check.source_fingerprint([Path("b")])
            self.assertNotEqual(first, content_changed)
            self.assertNotEqual(content_changed, path_changed)


def run_cli(root, files, exceptions, argv=None, scan_result=None):
    """Run the real CLI with source/tool boundaries replaced by offline fixtures."""
    args = list(argv or [])
    if scan_result is None:
        scan_result = ([], [], [])
    output, errors = io.StringIO(), io.StringIO()
    replacements = {
        "ROOT": Path(root), "source_files": lambda: files,
        "module_cache": lambda: Path(root), "scan_go_modules": lambda _cache: scan_result,
        "license_exceptions": lambda: exceptions, "own_package_advisories": lambda: [],
        "release_gaps": lambda *_args: [],
    }
    with patch.multiple(license_check, **replacements), patch.object(sys, "argv", ["license_check", *args]), \
            contextlib.redirect_stdout(output), contextlib.redirect_stderr(errors):
        code = license_check.main()
    return code, output.getvalue(), errors.getvalue()


class MainCliTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.lock = self.root / "package-lock.json"
        self.files = [Path("package-lock.json")]

    def write_lock(self, license_value="MIT"):
        self.lock.write_text(json.dumps({"lockfileVersion": 3, "packages": {
            "": {}, "node_modules/fixture": {"version": "1.0.0", "license": license_value}}}))

    def test_clean_cli_run_returns_zero(self):
        self.write_lock()
        self.assertEqual(run_cli(self.root, self.files, ([], []))[0], 0)

    def test_active_finding_and_expired_exception_return_one(self):
        self.write_lock("GPL-3.0")
        self.assertEqual(run_cli(self.root, self.files, ([], []))[0], 1)
        self.write_lock()
        expired = [{"id": "expired", "scanner": "license_check"}]
        self.assertEqual(run_cli(self.root, self.files, ([], expired))[0], 1)

    def test_malformed_lockfile_and_scanner_error_return_two(self):
        self.lock.write_text("{")
        malformed = run_cli(self.root, self.files, ([], []))
        self.assertEqual(malformed[0], 2)
        self.assertIn("SCANNER ERROR", malformed[2])
        self.write_lock()
        scanner = run_cli(self.root, self.files, ([], []), scan_result=([], [], ["go list failed"]))
        self.assertEqual(scanner[0], 2)

    def test_unwritable_text_and_json_reports_return_two(self):
        self.write_lock()
        blocker = self.root / "not-a-directory"
        blocker.write_text("block")
        for flag in ("--report", "--json-report"):
            with self.subTest(flag=flag):
                result = run_cli(self.root, self.files, ([], []),
                                 argv=[flag, str(blocker / "report")])
                self.assertEqual(result[0], 2)
                self.assertIn("report failure", result[2])


if __name__ == "__main__":
    unittest.main()
