"""Rendered-artifact contract gate: pod identity of the cloud chart.

The chart is packaged with `helm package` and rendered from that archive into
a non-default namespace, the way operators install it. Expected identities are
hand-written here; none is read back from the chart.

P1 default values, every shipped region overlay and the HA profile create one
   account, `<release>-yabanin`, that never mounts an API token, and bind the
   gateway, admin and MCP pods to it.
P2 serviceAccount.name renames the created account and moves every pod.
P3 serviceAccount.create=false renders no account, binds every pod to the named
   external account and changes nothing else.
P4 the archive carries every helper template the pod specs include.
P5 a name YAML would otherwise read as a number, null or boolean ("123",
   "null", "true") stays a string at the account and every pod, created or
   external.
N1-N6 known-red values: an unnamed or null external account, a non-boolean
    create, a number-typed name, a malformed name and a non-object section
    fail the render naming the offending key instead of binding the namespace
    default account.
N7-N15 known-red documents: the historical misspelled reference, an account
    produced in another namespace, a workload on another account, an extra or
    renamed account, a dropped reference, a token-mounting account, a
    pod-level token mount and a missing workload must fail the P1 assertion
    naming the resource.

Usage: python3 scripts/helm_serviceaccount_binding_test.py  (from repo root; helm required)
"""
import copy
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "deploy/helm/yabanin"
RELEASE = "sa-binding"
NAMESPACE = "sa-binding-ns"
ACCOUNT = f"{RELEASE}-yabanin"  # the account an unconfigured release creates
EXTERNAL_ACCOUNT = "team-yabanin"
MISSPELLED_ACCOUNT = f"{RELEASE}-yabinin"  # the reference the chart shipped before the fix
WORKLOADS = ("gateway", "admin", "mcp")  # Deployment suffixes under RELEASE
MISTYPED_NAMES = ("123", "null", "true")  # schema-valid names a bare YAML scalar turns into non-strings
POD_SPEC_PATHS = {
    "Pod": ("spec",),
    "Deployment": ("spec", "template", "spec"),
    "StatefulSet": ("spec", "template", "spec"),
    "DaemonSet": ("spec", "template", "spec"),
    "Job": ("spec", "template", "spec"),
    "ReplicationController": ("spec", "template", "spec"),
    "CronJob": ("spec", "jobTemplate", "spec", "template", "spec"),
}


def helm(*arguments):
    """A helm command that must succeed; a failure surfaces with its stderr."""
    command = ["helm", *map(str, arguments)]
    result = subprocess.run(command, text=True, capture_output=True)
    if result.returncode != 0:
        raise AssertionError(f"{' '.join(command)} exited {result.returncode}: {result.stderr.strip()}")
    return result


def package_chart(directory):
    """`helm package` the source chart; the archive is what operators install."""
    helm("package", CHART, "-d", directory)
    archives = list(Path(directory).glob("*.tgz"))
    if len(archives) != 1:
        raise AssertionError(f"expected one packaged chart archive, found {len(archives)}")
    return archives[0]


def template_arguments(archive, arguments, release, namespace):
    """Arguments of the `helm template` every render and refusal runs."""
    return [str(argument) for argument in ("template", release, archive, "--namespace", namespace,
                                           "--kube-version", "1.25.0", *arguments)]


def render(archive, *arguments, release=RELEASE, namespace=NAMESPACE):
    rendered = helm(*template_arguments(archive, arguments, release, namespace))
    return [doc for doc in yaml.safe_load_all(rendered.stdout) if doc]


def refusal(archive, *arguments):
    """stderr of a render that must fail; a successful render is the defect."""
    command = ["helm", *template_arguments(archive, arguments, RELEASE, NAMESPACE)]
    result = subprocess.run(command, text=True, capture_output=True)
    if result.returncode == 0:
        raise AssertionError(f"render with {arguments} succeeded: pods would bind an unintended account")
    return result.stderr


def describe(doc):
    return f"{doc['kind']}/{doc['metadata']['name']}"


def pod_bearing(docs):
    return [doc for doc in docs if doc.get("kind") in POD_SPEC_PATHS]


def pod_spec(doc):
    """Pod spec of an object that starts pods; its absence is a broken render."""
    node = doc
    for key in POD_SPEC_PATHS[doc["kind"]]:
        node = node.get(key)
        if node is None:
            raise AssertionError(f"{describe(doc)}: renders no {'.'.join(POD_SPEC_PATHS[doc['kind']])}")
    return node


def workload(docs, suffix):
    """The one rendered `<RELEASE>-<suffix>` object that starts pods."""
    matches = [doc for doc in pod_bearing(docs) if doc["metadata"]["name"] == f"{RELEASE}-{suffix}"]
    if len(matches) != 1:
        raise AssertionError(f"expected one workload {RELEASE}-{suffix}, rendered {len(matches)}")
    return matches[0]


def service_account(docs):
    accounts = [doc for doc in docs if doc.get("kind") == "ServiceAccount"]
    if len(accounts) != 1:
        raise AssertionError(f"expected one ServiceAccount, rendered {len(accounts)}")
    return accounts[0]


def effective_namespace(doc, namespace):
    """Rendered docs omit `metadata.namespace`; an omitted value means the release namespace."""
    return doc["metadata"].get("namespace") or namespace


def assert_account_identities(docs, namespace, account, *, created):
    """The release namespace holds exactly the one expected account, or none
    when the account is provisioned outside the release."""
    accounts = [(effective_namespace(doc, namespace), doc["metadata"]["name"])
                for doc in docs if doc.get("kind") == "ServiceAccount"]
    expected = [(namespace, account)] if created else []
    if accounts != expected:
        raise AssertionError(f"rendered ServiceAccount identities {accounts}, expected {expected or 'none'}")


def assert_pods_run_as(docs, namespace, account):
    """Every pod the chart starts is in `namespace` and runs as `account`.
    Returns the names of the objects checked."""
    bound = set()
    for doc in pod_bearing(docs):
        identity = (effective_namespace(doc, namespace), pod_spec(doc).get("serviceAccountName"))
        if identity != (namespace, account):
            raise AssertionError(f"{describe(doc)}: runs as {identity}, expected {(namespace, account)}")
        bound.add(doc["metadata"]["name"])
    return bound


def assert_pod_identity(docs, release, namespace, account, *, created):
    """The account and every pod agree on one identity, and the named workloads were all checked."""
    assert_account_identities(docs, namespace, account, created=created)
    bound = assert_pods_run_as(docs, namespace, account)
    missing = [f"{release}-{suffix}" for suffix in WORKLOADS if f"{release}-{suffix}" not in bound]
    if missing:
        raise AssertionError(f"workloads missing from the render: {missing}")


def identity_names(docs):
    """Every spelled pod identity in the render: account names and pod `serviceAccountName`s."""
    return ([doc["metadata"]["name"] for doc in docs if doc.get("kind") == "ServiceAccount"]
            + [pod_spec(doc).get("serviceAccountName") for doc in pod_bearing(docs)])


def assert_no_token_mount(docs):
    """The render opts every workload out of an automatic API token mount: the
    chart-created account opts out and no pod spec overrides it with true (a
    pod-level setting wins over the account's; absent, null or false defers)."""
    for doc in docs:
        if doc.get("kind") == "ServiceAccount" and doc.get("automountServiceAccountToken") is not False:
            raise AssertionError(
                f"{describe(doc)}: automountServiceAccountToken is {doc.get('automountServiceAccountToken')!r}, expected False")
        if doc.get("kind") not in POD_SPEC_PATHS:
            continue
        setting = pod_spec(doc).get("automountServiceAccountToken")
        if setting is not None and setting is not False:
            raise AssertionError(f"{describe(doc)}: pod-level automountServiceAccountToken is {setting!r}, expected "
                                 "absent, null or False: it overrides the account's opt-out and mounts an API token")


def assert_default(docs):
    """The default contract: one created account, every pod on it, no token mount."""
    assert_pod_identity(docs, RELEASE, NAMESPACE, ACCOUNT, created=True)
    assert_no_token_mount(docs)


def misspell_every_reference(docs):
    for suffix in WORKLOADS:
        pod_spec(workload(docs, suffix))["serviceAccountName"] = MISSPELLED_ACCOUNT


def produce_account_elsewhere(docs):
    service_account(docs)["metadata"]["namespace"] = "other-ns"


def move_mcp_to_another_account(docs):
    pod_spec(workload(docs, "mcp"))["serviceAccountName"] = f"{RELEASE}-other"


def add_an_account_for_mcp(docs):
    docs.append({"apiVersion": "v1", "kind": "ServiceAccount", "metadata": {"name": f"{RELEASE}-other"}})
    move_mcp_to_another_account(docs)


def rename_account_everywhere(docs):
    service_account(docs)["metadata"]["name"] = f"{RELEASE}-other"
    for suffix in WORKLOADS:
        pod_spec(workload(docs, suffix))["serviceAccountName"] = f"{RELEASE}-other"


def drop_admin_reference(docs):
    del pod_spec(workload(docs, "admin"))["serviceAccountName"]


def mount_api_token(docs):
    service_account(docs)["automountServiceAccountToken"] = True


def mount_api_token_on_a_pod(docs):
    pod_spec(workload(docs, "gateway"))["automountServiceAccountToken"] = True


def drop_mcp(docs):
    docs.remove(workload(docs, "mcp"))


# mutant of the default render -> text the rejection must name
KNOWN_RED_DOCUMENTS = {
    "historical misspelled reference": (misspell_every_reference, MISSPELLED_ACCOUNT),
    "account produced in another namespace": (produce_account_elsewhere, "other-ns"),
    "workload on another account": (move_mcp_to_another_account, f"Deployment/{RELEASE}-mcp"),
    "extra account rendered": (add_an_account_for_mcp, f"{RELEASE}-other"),
    "account renamed everywhere": (rename_account_everywhere, f"{RELEASE}-other"),
    "dropped reference": (drop_admin_reference, f"Deployment/{RELEASE}-admin"),
    "token-mounting account": (mount_api_token, "automountServiceAccountToken"),
    "token-mounting pod": (mount_api_token_on_a_pod, f"Deployment/{RELEASE}-gateway"),
    "workload missing from the render": (drop_mcp, f"{RELEASE}-mcp"),
}

# hostile values -> key the render refusal must name
KNOWN_RED_VALUES = {
    "external account left unnamed": (("--set", "serviceAccount.create=false"), "serviceAccount.name"),
    "null section": (("--set", "serviceAccount=null"), "serviceAccount.name"),
    "non-boolean create": (("--set-string", "serviceAccount.create=false"), "serviceAccount.create"),
    "number-typed name": (("--set", "serviceAccount.name=123"), "serviceAccount.name"),
    "malformed external name": (("--set", "serviceAccount.create=false", "--set", "serviceAccount.name=Team_Yabanin"),
                                "serviceAccount.name"),
    "non-object section": (("--set", "serviceAccount=team"), "serviceAccount"),
}


class HelmServiceAccountBindingTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        scratch = tempfile.TemporaryDirectory(prefix="sa-binding-")
        cls.addClassCleanup(scratch.cleanup)
        cls.archive = package_chart(scratch.name)

    def test_default_account_binds_every_workload(self):
        overlays = [["-f", path] for path in sorted(CHART.glob("values-*.yaml"))]
        variants = [[], ["--set", "ha.enabled=true"], *overlays]
        self.assertTrue(overlays, "no shipped region overlays found")
        for variant in variants:
            with self.subTest(values=[str(argument) for argument in variant]):
                assert_default(render(self.archive, *variant))

    def test_named_created_account_binds_every_workload(self):
        docs = render(self.archive, "--set", f"serviceAccount.name={EXTERNAL_ACCOUNT}")
        assert_pod_identity(docs, RELEASE, NAMESPACE, EXTERNAL_ACCOUNT, created=True)
        assert_no_token_mount(docs)

    def test_external_account_is_not_rendered_and_changes_nothing_else(self):
        external = render(self.archive, "--set", "serviceAccount.create=false", "--set",
                          f"serviceAccount.name={EXTERNAL_ACCOUNT}")
        assert_pod_identity(external, RELEASE, NAMESPACE, EXTERNAL_ACCOUNT, created=False)
        created = render(self.archive, "--set", f"serviceAccount.name={EXTERNAL_ACCOUNT}")
        self.assertEqual([doc for doc in created if doc.get("kind") != "ServiceAccount"], external)

    def test_external_account_renders_without_the_account_template(self):
        docs = render(self.archive, "--set", "serviceAccount.create=false", "--set",
                      f"serviceAccount.name={EXTERNAL_ACCOUNT}", "--set", "pdb.gateway.enabled=false",
                      "--set", "pdb.admin.enabled=false")
        assert_pod_identity(docs, RELEASE, NAMESPACE, EXTERNAL_ACCOUNT, created=False)

    def test_identity_follows_release_and_namespace(self):
        docs = render(self.archive, release="acme.prod-1", namespace="acme")
        assert_pod_identity(docs, "acme.prod-1", "acme", "acme.prod-1-yabanin", created=True)

    def test_names_yaml_would_mistype_stay_strings(self):
        for created in (True, False):
            for name in MISTYPED_NAMES:
                with self.subTest(created=created, name=name):
                    docs = render(self.archive, "--set", f"serviceAccount.create={created}",
                                  "--set-string", f"serviceAccount.name={name}")
                    assert_pod_identity(docs, RELEASE, NAMESPACE, name, created=created)
                    for spelled in identity_names(docs):
                        self.assertIsInstance(spelled, str)
                        self.assertEqual(spelled, name)

    def test_explicit_pod_level_opt_out_stays_accepted(self):
        docs = render(self.archive)
        for suffix in WORKLOADS:
            pod_spec(workload(docs, suffix))["automountServiceAccountToken"] = False
        assert_default(docs)

    def test_archive_carries_every_helper_template(self):
        source = {str(path.relative_to(CHART)) for path in (CHART / "templates").glob("_*.tpl")}
        with tarfile.open(self.archive) as tar:
            packaged = {name.split("/", 1)[1] for name in tar.getnames() if "/templates/_" in name}
        self.assertTrue(source, "no helper templates to check: ran vacuously")
        self.assertEqual(packaged, source)

    def test_unnamed_or_malformed_account_values_fail_the_render(self):
        for label, (arguments, key) in KNOWN_RED_VALUES.items():
            with self.subTest(case=label):
                self.assertIn(key, refusal(self.archive, *arguments))

    def test_known_red_documents_fail_naming_the_resource(self):
        stock = render(self.archive)
        assert_default(stock)
        for label, (mutate, named) in KNOWN_RED_DOCUMENTS.items():
            with self.subTest(case=label):
                mutant = copy.deepcopy(stock)
                mutate(mutant)
                with self.assertRaises(AssertionError) as caught:
                    assert_default(mutant)
                self.assertIn(named, str(caught.exception))


if __name__ == "__main__":
    unittest.main()
