# SPDX-License-Identifier: Apache-2.0

import re
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parents[3]
GO_TEST = "pkg/gateway/messages_claude_real_test.go"
VERSION = r"[0-9]+\.[0-9]+\.[0-9]+"
DIGEST = r"[0-9a-f]{64}"


class ClaudeClientVersionTests(unittest.TestCase):
    def matches(self, path, pattern):
        return re.findall(pattern, (ROOT / path).read_text(encoding="utf-8"), re.MULTILINE)

    def go_pin(self, constant, value_pattern):
        values = self.matches(GO_TEST, rf'^\s*{constant}\s*=\s*"({value_pattern})"\s*$')
        self.assertEqual(len(values), 1, f"expected one {constant} pin in {GO_TEST}")
        return values[0]

    def test_matrix_version_matches_go_pin(self):
        versions = self.matches("docs/clients/compatibility-matrix.md", r"^\| ([^|]+?) \| Claude Code \|")
        self.assertEqual(versions, [self.go_pin("claudeExpectedVersion", VERSION)])

    def test_guide_version_matches_go_pin(self):
        versions = self.matches("docs/clients/claude-code.md", rf"^The real-binary suite uses Claude Code ({VERSION})$")
        self.assertEqual(versions, [self.go_pin("claudeExpectedVersion", VERSION)])

    def test_documented_executable_digests_match_go_pin(self):
        digest = self.go_pin("claudeExpectedSHA256", DIGEST)
        for path in ("docs/clients/claude-code.md", "docs/clients/compatibility-matrix.md"):
            with self.subTest(path=path):
                self.assertEqual(self.matches(path, rf"executable SHA-256\s+`({DIGEST})`"), [digest], path)

    def test_workflow_package_and_executable_match_go_pins(self):
        version = self.go_pin("claudeExpectedVersion", VERSION)
        digest = self.go_pin("claudeExpectedSHA256", DIGEST)
        for workflow in ("ci.yml", "quality.yml"):
            with self.subTest(workflow=workflow):
                path = f".github/workflows/{workflow}"
                self.assertEqual(self.matches(path, rf"@anthropic-ai/claude-code-linux-x64@({VERSION})\s*$"), [version])
                self.assertEqual(self.matches(path, rf"'({DIGEST})' \"\$claude_bin\" \| sha256sum --check --strict"), [digest])


if __name__ == "__main__":
    unittest.main()
