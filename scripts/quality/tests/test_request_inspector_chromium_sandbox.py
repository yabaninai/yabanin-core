import unittest
from pathlib import Path


SPEC = Path(__file__).parents[3] / "web/dashboard/src/pages/requestInspector.browser.test.ts"


class RequestInspectorChromiumSandboxTest(unittest.TestCase):
    def test_selected_browser_spec_explicitly_enables_chromium_sandbox(self):
        source = SPEC.read_text()

        self.assertEqual(source.count("chromium.launch("), 1)
        self.assertIn("chromium.launch({ chromiumSandbox: true })", source)
        self.assertNotIn("--no-sandbox", source)


if __name__ == "__main__":
    unittest.main()
