"""Keep CI Helm action references bound to the verified upstream release."""
from pathlib import Path
import re
import unittest


ROOT = Path(__file__).resolve().parents[1]
HELM_VERSION = "v3.16.4"
HELM_GIT_COMMIT = "7877b45b63f95635153b29a42c0c2f4273ec45ca"
HELM_ARCHIVE = f"helm-{HELM_VERSION}-linux-amd64.tar.gz"
HELM_ARCHIVE_SHA256 = "fc307327959aa38ed8f9f7e66d45492bb022a66c3e5da6063958254b9767d179"


class HelmVersionPinContractTests(unittest.TestCase):
    def test_workflow_pins_match_verified_upstream_archive(self):
        # get.helm.sh archive digest and Helm GitCommit independently identify
        # the final release; all workflow setup-helm refs must select that release.
        self.assertEqual(HELM_ARCHIVE, "helm-v3.16.4-linux-amd64.tar.gz")
        self.assertEqual(
            HELM_ARCHIVE_SHA256,
            "fc307327959aa38ed8f9f7e66d45492bb022a66c3e5da6063958254b9767d179",
        )
        self.assertEqual(HELM_GIT_COMMIT, "7877b45b63f95635153b29a42c0c2f4273ec45ca")

        expected_counts = {".github/workflows/ci.yml": 2,
                           ".github/workflows/quality.yml": 1}
        for workflow, expected_count in expected_counts.items():
            text = (ROOT / workflow).read_text(encoding="utf-8")
            references = re.findall(
                r"uses:\s*azure/setup-helm@v5\s*\n\s*with:\s*\n\s*version:\s*(\S+)",
                text,
            )
            self.assertEqual(references, [HELM_VERSION] * expected_count, workflow)


if __name__ == "__main__":
    unittest.main()
