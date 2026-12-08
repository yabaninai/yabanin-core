"""Verify the Helm installed by setup-helm and its workflow registration."""
from pathlib import Path
import argparse
import contextlib
import hashlib
import io
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock


ROOT = Path(__file__).resolve().parents[1]
HELM_VERSION = "v3.16.4"
HELM_GIT_COMMIT = "7877b45b63f95635153b29a42c0c2f4273ec45ca"
HELM_ARCHIVE_SHA256 = "fc307327959aa38ed8f9f7e66d45492bb022a66c3e5da6063958254b9767d179"
IDENTITY_COMMAND = "python3 scripts/helm_version_pin_contract_test.py --verify-installed"


def installed_identity(helm_bin):
    result = subprocess.run(
        [helm_bin, "version", "--template", "{{.Version}} {{.GitCommit}}"],
        check=True,
        capture_output=True,
        text=True,
    )
    actual = result.stdout.strip()
    expected = f"{HELM_VERSION} {HELM_GIT_COMMIT}"
    if actual != expected:
        raise RuntimeError(f"installed Helm identity mismatch: expected {expected!r}, got {actual!r}")
    return actual


def verify_installed(helm_bin=None):
    executable = helm_bin or shutil.which("helm")
    if not executable:
        raise RuntimeError("helm executable not found after setup-helm")
    actual = installed_identity(executable)
    with open(executable, "rb") as binary:
        binary_digest = hashlib.file_digest(binary, "sha256").hexdigest()
    evidence = (
        f"Helm identity verified: {actual}; "
        f"release archive SHA-256 (pinned reference, not a downloaded-byte check): {HELM_ARCHIVE_SHA256}; "
        f"installed binary SHA-256 (observed): {binary_digest}"
    )
    print(evidence)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as output:
            output.write(f"### Helm installation identity\n\n{evidence}\n")


class HelmVersionPinContractTests(unittest.TestCase):
    def test_workflow_registers_identity_check_immediately_after_setup(self):
        import yaml

        expected = {".github/workflows/ci.yml": 2, ".github/workflows/quality.yml": 1}
        for workflow, count in expected.items():
            data = yaml.safe_load((ROOT / workflow).read_text(encoding="utf-8"))
            setup_count = 0
            for job in data["jobs"].values():
                steps = job.get("steps", [])
                for index, step in enumerate(steps):
                    if step.get("uses", "").startswith("azure/setup-helm@"):
                        setup_count += 1
                        self.assertEqual(step.get("with", {}).get("version"), HELM_VERSION, workflow)
                        self.assertLess(index + 1, len(steps), workflow)
                        self.assertEqual(steps[index + 1].get("run", "").strip(), IDENTITY_COMMAND, workflow)
            self.assertEqual(setup_count, count, workflow)

    def test_installed_helm_requires_exact_effective_version_and_commit(self):
        cases = (
            ("v3.16.4 7877b45b63f95635153b29a42c0c2f4273ec45ca", True),
            ("v3.16.3 7877b45b63f95635153b29a42c0c2f4273ec45ca", False),
            ("v3.16.4 deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", False),
        )
        for identity, accepted in cases:
            with self.subTest(identity=identity), tempfile.TemporaryDirectory() as directory:
                fake_helm = Path(directory) / "helm"
                fake_helm.write_text(
                    "#!/bin/sh\nprintf '%s\\n' " + repr(identity) + "\n",
                    encoding="utf-8",
                )
                fake_helm.chmod(0o755)
                if accepted:
                    self.assertEqual(installed_identity(str(fake_helm)), identity)
                else:
                    with self.assertRaises((RuntimeError, subprocess.CalledProcessError)):
                        installed_identity(str(fake_helm))

    def test_identity_evidence_distinguishes_pinned_archive_from_observed_binary(self):
        with tempfile.TemporaryDirectory() as directory:
            fake_helm = Path(directory) / "helm"
            fake_helm.write_text(
                "#!/bin/sh\nprintf '%s\\n' 'v3.16.4 7877b45b63f95635153b29a42c0c2f4273ec45ca'\n",
                encoding="utf-8",
            )
            fake_helm.chmod(0o755)
            summary = Path(directory) / "summary.md"
            output = io.StringIO()
            with mock.patch.dict(os.environ, {"GITHUB_STEP_SUMMARY": str(summary)}), contextlib.redirect_stdout(output):
                verify_installed(str(fake_helm))
            evidence = output.getvalue()
            self.assertIn("release archive SHA-256 (pinned reference, not a downloaded-byte check)", evidence)
            self.assertIn("installed binary SHA-256 (observed):", evidence)
            self.assertEqual(summary.read_text(encoding="utf-8").strip().splitlines()[-1], evidence.strip())


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--verify-installed", action="store_true")
    parser.add_argument("--helm-bin")
    args = parser.parse_args()
    if args.verify_installed:
        verify_installed(args.helm_bin)
        return 0
    suite = unittest.defaultTestLoader.loadTestsFromTestCase(HelmVersionPinContractTests)
    return 0 if unittest.TextTestRunner(verbosity=2).run(suite).wasSuccessful() else 1


if __name__ == "__main__":
    sys.exit(main())
