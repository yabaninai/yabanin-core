import io
import runpy
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path


REPO = Path(__file__).resolve().parents[3]
SCRIPT = Path("scripts/docs_lang_check.py")
ALLOWLIST = "scripts/docs_lang_allowlist.txt"


class DocsLanguageTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "repo"
        self.root.mkdir()

    def write(self, name, content):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")

    def check(self, expected_exit, *arguments):
        result = subprocess.run(
            [sys.executable, "-B", SCRIPT, *arguments], cwd=REPO,
            capture_output=True, encoding="utf-8", timeout=10,
        )
        self.assertEqual(result.returncode, expected_exit, result.stdout + result.stderr)
        self.assertEqual(result.stderr, "")
        return result.stdout

    def fixture(self, expected_exit):
        return self.check(expected_exit, "--root", self.root)

    def test_english_public_docs_pass(self):
        for name in ("README.md", "SECURITY.md", "CONTRIBUTING.md", "docs/sub/a.md",
                     "docs/sub/b.mdx"):
            self.write(name, "Public documentation: Ω.\n")
        self.assertEqual(self.fixture(0), "docs-lang: OK (0 allowlist entries)\n")

    def test_public_findings_print_exact_entries(self):
        for name in ("README.md", "SECURITY.md", "CONTRIBUTING.md", "docs/a.md"):
            self.write(name, "English\nЯ\n")
        self.write("docs/sub/b.mdx", "English\nЇ\n")
        output = self.fixture(1).splitlines()
        self.assertEqual(output[0], "docs-lang: 5 finding(s)")
        for name, text, digest in (
            ("README.md", "Я", "52b99c2a977b538a"),
            ("SECURITY.md", "Я", "52b99c2a977b538a"),
            ("CONTRIBUTING.md", "Я", "52b99c2a977b538a"),
            ("docs/a.md", "Я", "52b99c2a977b538a"),
            ("docs/sub/b.mdx", "Ї", "d44e7e4ec74ecdd6"),
        ):
            self.assertIn(f"FAIL: {name}:2: cyrillic found: '{text}'", output)
            self.assertIn(f"  allowlist entry ({ALLOWLIST}): {name}:{digest}", output)

    def test_extended_cyrillic_reports_each_character(self):
        self.write("SECURITY.md", "English\n")
        for codepoint in (0x0500, 0x052F, 0x2DE0, 0x2DFF, 0xA640, 0xA69F,
                          0x1C80, 0x1C8F, 0x1E030, 0x1E08F, 0x1D2B, 0x1D78,
                          0xFE2E, 0xFE2F):
            with self.subTest(codepoint=hex(codepoint)):
                char = chr(codepoint)
                self.write("docs/page.md", f"English\n{char}\n")
                self.assertIn(f"FAIL: docs/page.md:2: cyrillic found: {char!r}\n",
                              self.fixture(1))

    def test_markdown_suffix_case_does_not_hide_findings(self):
        self.write("SECURITY.md", "English\n")
        for suffix in ("MD", "MDX", "Md", "mDx"):
            with self.subTest(suffix=suffix):
                name = f"docs/nested/page.{suffix}"
                self.write(name, "English\nЯ\n")
                self.assertIn(f"{name}:52b99c2a977b538a\n", self.fixture(1))
                (self.root / name).unlink()

    def test_allowlist_binds_path_and_exact_line(self):
        self.write(ALLOWLIST, "# exception\n\ndocs/a.md:d44e7e4ec74ecdd6\n")
        self.write("docs/a.md", "Ї\n")
        self.assertEqual(self.fixture(0), "docs-lang: OK (1 allowlist entry)\n")
        self.write("docs/a.md", "Ї!\n")
        self.assertIn("docs/a.md:d1d438d48e166893\n", self.fixture(1))
        (self.root / "docs/a.md").unlink()
        self.write("docs/b.md", "Ї\n")
        self.assertIn("docs/b.md:d44e7e4ec74ecdd6\n", self.fixture(1))

    def test_only_plans_subtree_excluded(self):
        self.write("README.md", "English\n")
        self.write("docs/plans/internal.md", "Я\n")
        self.assertEqual(self.fixture(0), "docs-lang: OK (0 allowlist entries)\n")
        self.write("docs/plans_public/x.md", "Я\n")
        output = self.fixture(1)
        self.assertIn("docs/plans_public/x.md:52b99c2a977b538a\n", output)
        self.assertNotIn("internal.md", output)

    def test_malformed_allowlist(self):
        self.write("README.md", "English\n")
        for entry in ("a.md:1234", "a.md:D44E7E4EC74ECDD6", "../a.md:d44e7e4ec74ecdd6",
                      "docs/../a.md:d44e7e4ec74ecdd6", "a.mdd44e7e4ec74ecdd6",
                      "/a.md:d44e7e4ec74ecdd6", "a.md:d44e7e4ec74ecdd6 # note"):
            with self.subTest(entry=entry):
                self.write(ALLOWLIST, "# comment\n" + entry + "\n")
                self.assertIn(f"{ALLOWLIST}:2: malformed allowlist entry", self.fixture(1))

    def test_non_utf8_allowlist(self):
        self.write("README.md", "English\n")
        (self.root / "scripts").mkdir()
        (self.root / ALLOWLIST).write_bytes(b"#\xff\n")
        self.assertIn(f"{ALLOWLIST}: unreadable:", self.fixture(1))

    def test_allowlist_is_not_a_regular_file(self):
        self.write("README.md", "English\n")
        (self.root / ALLOWLIST).mkdir(parents=True)
        self.assertIn(f"{ALLOWLIST}: allowlist is not a regular file", self.fixture(1))

    def test_non_utf8_markdown(self):
        (self.root / "README.md").write_bytes(b"English\n\xff\n")
        self.assertIn("FAIL: README.md: unreadable:", self.fixture(1))

    def test_crlf_and_duplicate_allowlist_keys(self):
        (self.root / "README.md").write_bytes("English\r\nЯ\r\n".encode("utf-8"))
        key = "README.md:52b99c2a977b538a"
        output = self.fixture(1)
        self.assertIn("FAIL: README.md:2: cyrillic found: 'Я'\n", output)
        self.assertIn(f"  allowlist entry ({ALLOWLIST}): {key}\n", output)
        (self.root / "scripts").mkdir()
        (self.root / ALLOWLIST).write_bytes(f"{key}\r\n{key}\r\n".encode("ascii"))
        self.assertEqual(self.fixture(0), "docs-lang: OK (1 allowlist entry)\n")
        self.write("SECURITY.md", "Я\n")
        self.assertIn("SECURITY.md:52b99c2a977b538a\n", self.fixture(1))

    def test_symlinked_allowlist_cannot_grant_exception(self):
        self.write("README.md", "Я\n")
        self.write(ALLOWLIST, "README.md:52b99c2a977b538a\n")
        self.assertEqual(self.fixture(0), "docs-lang: OK (1 allowlist entry)\n")
        path = self.root / ALLOWLIST
        outside = self.root.parent / "external-scripts"
        path.parent.rename(outside)
        path.parent.symlink_to(outside, target_is_directory=True)
        diagnostic = f"FAIL: {path.parent}: symlink not allowed\n"
        self.assertIn(diagnostic, self.fixture(1))
        check_docs = runpy.run_path(str(REPO / SCRIPT))["check_docs"]
        with redirect_stdout(io.StringIO()) as output:
            self.assertEqual(check_docs(self.root, allowlist_path=path), 1)
        self.assertIn(diagnostic, output.getvalue())
        path.parent.unlink()
        path.parent.mkdir()
        path.symlink_to(outside / path.name)
        self.assertIn(f"FAIL: {path}: symlink not allowed\n", self.fixture(1))

    def test_symlinks_are_not_scan_targets(self):
        self.write("SECURITY.md", "English\n")
        outside = self.root.parent / "outside"
        outside.mkdir()
        canary = outside / "external.md"
        canary.write_text("Я external content\n", encoding="utf-8")
        for name, target in (("README.md", canary), ("docs", outside),
                             ("docs/file.md", canary), ("docs/sub", outside),
                             ("docs/image.png", canary), ("docs/plans/nested", outside),
                             ("docs/missing", outside / "missing")):
            with self.subTest(name=name):
                link = self.root / name
                link.parent.mkdir(parents=True, exist_ok=True)
                link.symlink_to(target)
                output = self.fixture(1)
                self.assertIn(f"{link}: symlink not allowed", output)
                self.assertNotIn("external content", output)
                link.unlink()

    def test_empty_scan_fails(self):
        self.assertIn("FAIL: no scannable documentation files", self.fixture(1))
        self.write("docs/plans/internal.md", "English\n")
        self.write("docs/note.txt", "English\n")
        self.assertIn("FAIL: no scannable documentation files", self.fixture(1))

    def test_live_repository_default_cli(self):
        self.assertRegex(self.check(0), r"\Adocs-lang: OK \(\d+ allowlist entr(?:y|ies)\)\n\Z")
