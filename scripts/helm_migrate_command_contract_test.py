"""Packaged-chart contract gate: the shipped `migrate` init container.

P1 the cloud chart as `helm package` ships it, with its default values and
   with each regional overlay inside the package, runs `migrate` as an init
   container of <release>-gateway: the release image, no command override (the
   image entrypoint) and args exactly ["migrate"]. The image's own default
   argument is "gateway", so a dropped or altered argument would serve traffic
   from the init container instead of migrating.
P2 that container's YABANIN_PG_URI is a required secretKeyRef to
   <release>-secrets/pg_uri, where <release>-secrets is the Secret the same
   release renders, carrying exactly the configured secrets.pg_uri bytes.
P3 an override through the existing secrets.pg_uri value moves those bytes and
   nothing else in the render; another release name moves the reference and the
   Secret together.
N1-N6 known-red mutants of a clean render must fail for their own reason:
   absent binding, wrong mapping, misplaced or wrong command, optional flag,
   wrong producer bytes.

Nothing is installed or contacted.

Usage: python3 scripts/helm_migrate_command_contract_test.py  (from repo root; helm required)
"""
import base64
import copy
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "deploy/helm/yabanin"
POD_SECTIONS = ("initContainers", "containers")
MIGRATE_ARGS = ["migrate"]
ENV = "YABANIN_PG_URI"
KEY = "pg_uri"
# Regional overlays the package must ship.
OVERLAYS = ("values-eu.yaml", "values-in.yaml", "values-sg.yaml")

# Hand-picked bytes that Helm values, YAML and base64 could each reshape.
# Synthetic, password-free, .invalid hosts; one per release.
PG_URIS = {
    "alpha": "postgres://migrator@db-a.invalid:5433/yabanin?sslmode=verify-full&app=o%27donnell%20x&opt=a=b",
    "beta": "postgres://migrator@db-b.invalid:6543/yabanin?sslmode=require&app=a%2Fb%20c&opt=d=e",
}


def package_chart(directory):
    """`helm package` the cloud chart into `directory`.

    Returns the archive and, unpacked beside it, each regional overlay the
    package ships; a package whose overlays differ from the oracle is broken.
    """
    packed = subprocess.run(["helm", "package", str(CHART), "--destination", str(directory)],
                            text=True, capture_output=True)
    if packed.returncode != 0:
        raise AssertionError(f"helm package exited {packed.returncode}: {packed.stderr.strip()}")
    archive, = directory.glob("*.tgz")
    overlays = []
    with tarfile.open(archive) as tar:
        members = sorted(name for name in tar.getnames() if name.startswith(f"{CHART.name}/values-"))
        if members != [f"{CHART.name}/{name}" for name in OVERLAYS]:
            raise AssertionError(f"the package ships {members}, expected the regional overlays {OVERLAYS}")
        for member in members:
            overlays.append(directory / Path(member).name)
            overlays[-1].write_bytes(tar.extractfile(member).read())
    return archive, overlays


def render(archive, release, values_file=None, values=None):
    """`helm template` of the packaged chart; it contacts no cluster."""
    args = ["helm", "template", release, str(archive), "--kube-version", "1.25.0"]
    if values_file:
        args += ["--values", str(values_file)]
    if values is not None:
        args += ["--values", "-"]
    rendered = subprocess.run(args, input=None if values is None else json.dumps(values),
                              text=True, capture_output=True)
    if rendered.returncode != 0:
        raise AssertionError(f"helm template {release} exited {rendered.returncode}: {rendered.stderr.strip()}")
    return [doc for doc in yaml.safe_load_all(rendered.stdout) if doc]


def only(items, what):
    """The one item in `items`; zero or several is a broken render and is named."""
    items = list(items)
    if len(items) != 1:
        raise AssertionError(f"expected exactly one {what}, found {len(items)}")
    return items[0]


def gateway_pod(docs, release):
    """Pod spec of the rendered `<release>-gateway` Deployment."""
    deployment = only((doc for doc in docs if doc["kind"] == "Deployment"
                       and doc["metadata"]["name"] == f"{release}-gateway"), f"{release}-gateway Deployment")
    return deployment["spec"]["template"]["spec"]


def pod_section(pod, section):
    """Containers a pod section lists; YAML null schedules none there."""
    containers = pod.get(section)
    if containers is None:
        return []
    if not isinstance(containers, list):
        raise AssertionError(f"pod spec {section!r} must be a list of containers, rendered {type(containers).__name__}")
    return containers


def migrate_container(docs, release):
    """The `migrate` container, which must run only as an init container of <release>-gateway."""
    pod = gateway_pod(docs, release)
    placements = [section for section in POD_SECTIONS
                  for container in pod_section(pod, section) if container["name"] == "migrate"]
    if placements != ["initContainers"]:
        raise AssertionError(
            f"'migrate' must run only as an init container of {release}-gateway; pod sections holding it: {placements}")
    return only((container for container in pod_section(pod, "initContainers") if container["name"] == "migrate"),
                "migrate init container")


def secret_data(docs, name):
    """`data` of the Secret `name` that the release renders."""
    secret = only((doc for doc in docs if doc["kind"] == "Secret" and doc["metadata"]["name"] == name),
                  f"Secret {name!r}")
    return secret.get("data") or {}


def secret_key_bytes(docs, name, key):
    """Decoded bytes of `key` in the Secret `name` that the release renders."""
    data = secret_data(docs, name)
    if key not in data:
        raise AssertionError(f"Secret {name!r} does not carry key {key!r} (keys: {sorted(data)})")
    # the shipped empty placeholder renders as a YAML null value
    return base64.b64decode(data[key] or "")


def pg_uri_reference(docs, release):
    """secretKeyRef of the migrate init container's YABANIN_PG_URI env."""
    entries = [entry for entry in migrate_container(docs, release).get("env") or [] if entry["name"] == ENV]
    entry = only(entries, f"{ENV} env of the {release}-gateway migrate container")
    if "secretKeyRef" not in (entry.get("valueFrom") or {}):
        raise AssertionError(f"{release}-gateway migrate {ENV} must be a secretKeyRef into the release Secret, got {entry!r}")
    return entry["valueFrom"]["secretKeyRef"]


def assert_runs_release_migrate(docs, release):
    """The migrate init container runs the release image's `migrate` command.

    The image entrypoint is the release binary and its own default argument is
    "gateway": without the explicit argument the init container would serve
    traffic instead of migrating.
    """
    pod = gateway_pod(docs, release)
    migrate = migrate_container(docs, release)
    gateway = only((container for container in pod_section(pod, "containers") if container["name"] == "gateway"),
                   "gateway container")
    command, args, image = migrate.get("command"), migrate.get("args"), migrate["image"]
    if (command, args, image) != (None, MIGRATE_ARGS, gateway["image"]):
        raise AssertionError(
            f"{release}-gateway migrate must run the release image {gateway['image']!r} with no command and "
            f"args {MIGRATE_ARGS}; got image={image!r} command={command!r} args={args!r}")


def assert_reads_release_secret(docs, release, uri):
    """The migrate init container reads required key `pg_uri` of the Secret its
    own release renders, and that key is exactly the configured `uri` bytes."""
    name = f"{release}-secrets"
    ref = pg_uri_reference(docs, release)
    observed = (ref.get("name"), ref.get("key"))
    if observed != (name, KEY):
        raise AssertionError(f"{release}-gateway migrate {ENV} must read Secret {name!r} key {KEY!r}, got {observed!r}")
    if ref.get("optional", False) is not False:
        raise AssertionError(
            f"{release}-gateway migrate {ENV} must be a required Secret reference, got optional={ref['optional']!r}")
    decoded = secret_key_bytes(docs, name, KEY)
    if decoded != uri.encode("utf-8"):
        raise AssertionError(f"Secret {name!r} key {KEY!r} read by {release}-gateway migrate decodes to {decoded!r}, "
                             f"not the configured {uri!r}")


def assert_migrate_contract(docs, release, uri):
    assert_runs_release_migrate(docs, release)
    assert_reads_release_secret(docs, release, uri)


def set_fields(mapping, **fields):
    """Set `fields` on a mapping that is already a private copy; None removes the field."""
    for field, value in fields.items():
        if value is None:
            mapping.pop(field, None)
        else:
            mapping[field] = value


def with_migrate(docs, release, **fields):
    """Copy of rendered docs where the migrate init container carries `fields`."""
    mutant = copy.deepcopy(docs)
    set_fields(migrate_container(mutant, release), **fields)
    return mutant


def with_pg_uri_env(docs, release, entry):
    """Copy where the migrate container's YABANIN_PG_URI env is `entry`, absent when None."""
    mutant = copy.deepcopy(docs)
    container = migrate_container(mutant, release)
    container["env"] = [item for item in container.get("env") or [] if item["name"] != ENV]
    if entry is not None:
        container["env"].append(entry)
    return mutant


def with_pg_uri_ref(docs, release, **fields):
    """Copy where the migrate YABANIN_PG_URI secretKeyRef carries `fields`."""
    mutant = copy.deepcopy(docs)
    set_fields(pg_uri_reference(mutant, release), **fields)
    return mutant


def with_secret_bytes(docs, name, key, value):
    """Copy where Secret `name` holds `value` bytes under `key`, or lacks the key when None."""
    mutant = copy.deepcopy(docs)
    set_fields(secret_data(mutant, name), **{key: None if value is None else base64.b64encode(value).decode("ascii")})
    return mutant


def with_migrate_beside_gateway(docs, release):
    """Copy where the migrate container runs beside the gateway instead of before it."""
    mutant = copy.deepcopy(docs)
    pod = gateway_pod(mutant, release)
    pod["containers"] = pod_section(pod, "containers") + [migrate_container(mutant, release)]
    pod["initContainers"] = []
    return mutant


class HelmMigrateCommandContractTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        workspace = tempfile.TemporaryDirectory()  # outside every Git worktree
        cls.addClassCleanup(workspace.cleanup)
        cls.archive, overlays = package_chart(Path(workspace.name))
        # (values file, or None for the package defaults; its label)
        cls.variants = [(None, "packaged defaults"), *((path, path.name) for path in overlays)]

    def test_shipped_variants_bind_the_release_secret(self):
        for values_file, label in self.variants:
            with self.subTest(variant=label):
                # without operator values the shipped secrets.pg_uri placeholder is empty
                assert_migrate_contract(render(self.archive, "alpha", values_file), "alpha", "")

    def test_override_through_secrets_pg_uri_reaches_each_release(self):
        for values_file, label in self.variants:
            for release, uri in PG_URIS.items():
                with self.subTest(variant=label, release=release):
                    docs = render(self.archive, release, values_file, {"secrets": {"pg_uri": uri}})
                    assert_migrate_contract(docs, release, uri)

    def test_override_moves_only_the_secret_bytes(self):
        """The override is not shadowed by, or leaked into, any other rendered object."""
        for values_file, label in self.variants:
            with self.subTest(variant=label):
                pair = [render(self.archive, "alpha", values_file, {"secrets": {"pg_uri": uri}}) for uri in PG_URIS.values()]
                self.assertEqual(with_secret_bytes(pair[0], "alpha-secrets", KEY, None),
                                 with_secret_bytes(pair[1], "alpha-secrets", KEY, None))

    def clean_render(self):
        """A packaged-default render asserted clean first: the premise of every control."""
        release, uri = "alpha", PG_URIS["alpha"]
        docs = render(self.archive, release, None, {"secrets": {"pg_uri": uri}})
        assert_migrate_contract(docs, release, uri)
        return docs, release, uri

    def assert_rejected(self, docs, reason, release, uri):
        """The contract must fail `docs` naming `reason`."""
        with self.assertRaises(AssertionError, msg="negative control passed vacuously") as raised:
            assert_migrate_contract(docs, release, uri)
        self.assertIn(reason, str(raised.exception))

    def test_negative_control_absent_binding_fails(self):
        docs, release, uri = self.clean_render()
        absent = f"expected exactly one {ENV} env of the {release}-gateway migrate container, found 0"
        self.assert_rejected(with_pg_uri_env(docs, release, None), absent, release, uri)
        # the whole Secret imported with envFrom: the runner never reads a key under its literal name
        env_from = with_migrate(with_pg_uri_env(docs, release, None), release,
                                envFrom=[{"secretRef": {"name": f"{release}-secrets"}}])
        self.assert_rejected(env_from, absent, release, uri)
        self.assert_rejected(with_migrate(docs, release, env=None), absent, release, uri)
        for entry in ({"name": ENV, "value": uri},
                      {"name": ENV, "valueFrom": {"configMapKeyRef": {"name": f"{release}-config", "key": KEY}}}):
            with self.subTest(entry=entry):
                self.assert_rejected(with_pg_uri_env(docs, release, entry), f"{ENV} must be a secretKeyRef", release, uri)

    def test_negative_control_wrong_mapping_fails(self):
        docs, release, uri = self.clean_render()
        reason = f"must read Secret '{release}-secrets' key '{KEY}', got"
        for label, fields in (("another release's Secret", {"name": "beta-secrets"}),
                              ("wrong key", {"key": "uri"}),
                              ("removed name", {"name": None}),
                              ("removed key", {"key": None})):
            with self.subTest(control=label):
                self.assert_rejected(with_pg_uri_ref(docs, release, **fields), reason, release, uri)
        # Kubernetes lets the last of two same-named entries win: an ambiguous binding is not a binding
        duplicated = copy.deepcopy(docs)
        migrate_container(duplicated, release)["env"].append(
            {"name": ENV, "valueFrom": {"secretKeyRef": {"name": "beta-secrets", "key": KEY}}})
        self.assert_rejected(duplicated, f"expected exactly one {ENV} env of the {release}-gateway migrate container, found 2",
                             release, uri)

    def test_negative_control_misplaced_migrate_fails(self):
        docs, release, uri = self.clean_render()
        self.assert_rejected(with_migrate_beside_gateway(docs, release),
                             f"'migrate' must run only as an init container of {release}-gateway; pod sections holding it: "
                             "['containers']", release, uri)
        for rendered, reason in ((None, "pod sections holding it: ['containers']"),
                                 ("migrate", "pod spec 'initContainers' must be a list of containers, rendered str")):
            with self.subTest(rendered=rendered):
                mutant = with_migrate_beside_gateway(docs, release)
                gateway_pod(mutant, release)["initContainers"] = rendered
                self.assert_rejected(mutant, reason, release, uri)

    def test_negative_control_wrong_command_fails(self):
        docs, release, uri = self.clean_render()
        reason = f"{release}-gateway migrate must run the release image"
        for label, fields in (("gateway command", {"args": ["gateway"]}),
                              ("no argument: the image default is the gateway", {"args": None}),
                              ("extra flag", {"args": MIGRATE_ARGS + ["--force"]}),
                              ("command override", {"command": ["/bin/sh", "-c", "true"], "args": None}),
                              ("another image", {"image": "yabanin-gateway:0.0.0-other"})):
            with self.subTest(control=label):
                self.assert_rejected(with_migrate(docs, release, **fields), reason, release, uri)

    def test_negative_control_optional_flag_fails(self):
        docs, release, uri = self.clean_render()
        reason = f"{ENV} must be a required Secret reference"
        self.assert_rejected(with_pg_uri_ref(docs, release, optional=True), reason, release, uri)
        # Kubernetes reads an explicit false as required, like an absent flag
        assert_migrate_contract(with_pg_uri_ref(docs, release, optional=False), release, uri)

    def test_negative_control_wrong_producer_bytes_fail(self):
        docs, release, uri = self.clean_render()
        name = f"{release}-secrets"
        for label, value in (("another release's bytes", PG_URIS["beta"].encode("utf-8")),
                             ("the empty placeholder", b"")):
            with self.subTest(control=label):
                self.assert_rejected(with_secret_bytes(docs, name, KEY, value), f"decodes to {value!r}, not the configured",
                                     release, uri)
        self.assert_rejected(with_secret_bytes(docs, name, KEY, None), f"Secret {name!r} does not carry key {KEY!r}",
                             release, uri)
        no_secret = [doc for doc in docs if doc["kind"] != "Secret"]
        self.assert_rejected(no_secret, f"expected exactly one Secret {name!r}, found 0", release, uri)


if __name__ == "__main__":
    unittest.main()
