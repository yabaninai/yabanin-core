"""Rendered-chart contract gate: the migrate init container's PostgreSQL Secret.

P1 stock values and every shipped regional overlay bind the `migrate` init
   container of <release>-gateway to a required YABANIN_PG_URI from
   <release>-secrets/pg_uri, and that chart-rendered key decodes to the
   operator's secrets.pg_uri bytes.
P2 naming an operator-managed Secret (secrets.migration.existingSecret, with an
   optional existingSecretKey) re-points that one reference and changes nothing
   else in the render; name and key render as YAML strings, so a value such as
   123, null, true or 0123 reaches the API server as written.
P3 a key the chart-rendered Secret lacks, a malformed name or key (including
    the "." and ".."-prefixed keys Kubernetes refuses), and non-string values
    fail the render naming the offending value; the template guards also hold
    in a schema-free copy of the chart (Core CI's Helm v3.15.0 has no
    --skip-schema-validation flag).
Controls: the pre-fix shape and each broken reference, placement or byte of a
   clean render must fail the intended assertion for its reason.

Usage: python3 scripts/helm_migrate_pg_secret_contract_test.py  (from repo root; helm required)
"""
import base64
import contextlib
import copy
import json
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "deploy/helm/yabanin"
RELEASE = "mig-pg"
POD_SECTIONS = ("initContainers", "containers")
KEY_THE_RENDERED_SECRET_LACKS = ("secrets.migration.existingSecretKey=uri is not a key of the chart-rendered "
                                 "mig-pg-secrets Secret; set secrets.migration.existingSecret to an operator-managed "
                                 "Secret that carries it")
KEY_KUBERNETES_REJECTS = 'is not a valid Secret key: Kubernetes rejects "." and every key starting with ".."'

# Hand-picked bytes: punctuation that Helm values, YAML and base64 could each
# reshape. Synthetic, password-free, .invalid hosts; one per release.
PG_URIS = {
    "alpha": "postgres://owner@db.alpha.invalid:5432/yabanin?sslmode=verify-full&app=o'neil%20x&opt=a=b",
    "beta": "postgres://owner@db.beta.invalid:6543/yabanin?sslmode=require&app=b%2Fc&opt=d=e",
}

# A legal Secret name and key that unquoted YAML reads as an int, null or bool
# (0123 is the octal for 83) instead of the string the operator wrote.
YAML_AMBIGUOUS = ("123", "null", "true", "0123")


@contextlib.contextmanager
def schema_free_chart():
    """A disposable copy of the chart without values.schema.json, for renders
    that must meet only the template guards. Helm applies no value schema to it
    on any version; Core CI's v3.15.0 has no --skip-schema-validation flag."""
    with tempfile.TemporaryDirectory() as directory:
        chart = Path(directory) / CHART.name
        shutil.copytree(CHART, chart)
        (chart / "values.schema.json").unlink()
        yield chart


def template(values, release, values_file, chart):
    """`helm template` of the chart directory `chart`; it contacts no cluster,
    and values travel as JSON on stdin."""
    args = ["helm", "template", release, str(chart), "--kube-version", "1.25.0"]
    if values_file:
        args += ["--values", str(values_file)]
    command = [*args, "--values", "-"]
    return subprocess.run(command, input=json.dumps(values), text=True, capture_output=True, cwd=ROOT)


def helm(values, release=RELEASE, values_file=None, skip_schema=False):
    """`helm template` of the chart; `skip_schema` renders a schema-free copy
    of it instead, leaving only the template guards."""
    if not skip_schema:
        return template(values, release, values_file, CHART)
    with schema_free_chart() as chart:
        return template(values, release, values_file, chart)


def render(values, release=RELEASE, values_file=None, skip_schema=False):
    rendered = helm(values, release, values_file, skip_schema)
    if rendered.returncode != 0:
        raise AssertionError(f"helm template {release} exited {rendered.returncode}: {rendered.stderr.strip()}")
    return rendered.stdout


def documents(text):
    return [doc for doc in yaml.safe_load_all(text) if doc]


def migration(settings):
    """`settings` placed under secrets.migration."""
    return {"secrets": {"migration": settings}}


def gateway_pod(docs, release):
    """Pod spec of the rendered `<release>-gateway` Deployment."""
    deployments = [doc for doc in docs if doc["kind"] == "Deployment" and doc["metadata"]["name"] == f"{release}-gateway"]
    if len(deployments) != 1:
        raise AssertionError(f"expected one {release}-gateway Deployment, rendered {len(deployments)}")
    return deployments[0]["spec"]["template"]["spec"]


def migrate_containers(docs, release):
    """(pod section, container) for every `migrate` container in the gateway pod."""
    pod = gateway_pod(docs, release)
    return [(section, container) for section in POD_SECTIONS
            for container in pod.get(section) or [] if container["name"] == "migrate"]


def migrate_container(docs, release):
    """The `migrate` init container of the `<release>-gateway` pod."""
    placements = migrate_containers(docs, release)
    found_in = [section for section, _ in placements]
    if found_in != ["initContainers"]:
        raise AssertionError(
            f"'migrate' must run only as an init container of {release}-gateway; pod sections holding it: {found_in}")
    return placements[0][1]


def migrate_ref(docs, release):
    """secretKeyRef of the single `migrate` init container's single YABANIN_PG_URI env entry."""
    entries = [entry for entry in migrate_container(docs, release).get("env") or []
               if entry["name"] == "YABANIN_PG_URI"]
    if len(entries) > 1:
        raise AssertionError(f"{release}-gateway migrate container lists YABANIN_PG_URI {len(entries)} times; it must "
                             "list it exactly once (the entry listed last wins)")
    binding = entries[0] if entries else None
    if binding is None or "secretKeyRef" not in (binding.get("valueFrom") or {}):
        raise AssertionError(f"{release}-gateway migrate container has no YABANIN_PG_URI secretKeyRef env "
                             "(envFrom imports keys under literal names the runner never reads)")
    return binding["valueFrom"]["secretKeyRef"]


def assert_ref_strings(docs, release):
    """The migrate secretKeyRef name and key parse as YAML strings: unquoted, a
    value such as 123, null, true or 0123 reaches the API server as another type."""
    ref = migrate_ref(docs, release)
    for field in ("name", "key"):
        if not isinstance(ref.get(field), str):
            raise AssertionError(f"{release}-gateway migrate YABANIN_PG_URI secretKeyRef.{field} must be a YAML string, "
                                 f"got {type(ref.get(field)).__name__} {ref.get(field)!r}; the chart must quote it")


def rendered_key_bytes(docs, name, key):
    """Decoded bytes of key `key` in the rendered Secret `name`."""
    secrets = [doc for doc in docs if doc["kind"] == "Secret" and doc["metadata"]["name"] == name]
    if not secrets:
        raise AssertionError(f"no Secret {name!r} is rendered")
    data = secrets[0].get("data") or {}
    if key not in data:
        raise AssertionError(f"Secret {name!r} does not carry key {key!r} (keys: {sorted(data)})")
    return base64.b64decode(data[key])


def assert_migrate_binding(docs, release, name, key, uri=None):
    """The migrate init container reads required key `key` of Secret `name`; with
    `uri`, the rendered key must decode to exactly those bytes."""
    ref = migrate_ref(docs, release)
    observed = (ref.get("name"), ref.get("key"))
    if observed != (name, key):
        raise AssertionError(
            f"{release}-gateway migrate YABANIN_PG_URI must read Secret {name!r} key {key!r}, got {observed!r}")
    if ref.get("optional"):
        raise AssertionError(
            f"{release}-gateway migrate YABANIN_PG_URI must be a required Secret reference, got optional={ref['optional']!r}")
    if uri is not None:
        decoded = rendered_key_bytes(docs, name, key)
        if decoded != uri.encode("utf-8"):
            raise AssertionError(f"Secret {name!r} key {key!r} read by {release}-gateway migrate decodes to {decoded!r}, "
                                 f"not the configured {uri!r}")


def assert_only_migrate_reference_changed(stock, custom, release):
    """`custom` renders exactly like `stock` apart from the migrate secretKeyRef."""
    restored = copy.deepcopy(custom)
    ref = migrate_ref(restored, release)
    ref.clear()
    ref.update(migrate_ref(stock, release))
    changed = [f"{a['kind']}/{a['metadata']['name']}" for a, b in zip(stock, restored) if a != b]
    if len(stock) != len(restored) or changed:
        raise AssertionError(f"documents other than the migrate reference changed: {changed or 'the document count differs'}")


def with_migrate_ref(docs, release, **fields):
    """Copy of rendered docs whose migrate secretKeyRef has `fields` set (removed when None)."""
    mutant = copy.deepcopy(docs)
    ref = migrate_ref(mutant, release)
    for field, value in fields.items():
        if value is None:
            ref.pop(field, None)
        else:
            ref[field] = value
    return mutant


def with_pg_uri_env(docs, release, entry):
    """Copy of rendered docs where the migrate container's YABANIN_PG_URI env is
    `entry`, removed when None."""
    mutant = copy.deepcopy(docs)
    container = migrate_containers(mutant, release)[0][1]
    container["env"] = [e for e in container.get("env") or [] if e["name"] != "YABANIN_PG_URI"]
    if entry is not None:
        container["env"].append(entry)
    return mutant


def with_env_from_only(docs, release):
    """The pre-fix shape: the whole Secret imported with envFrom, no YABANIN_PG_URI env."""
    mutant = with_pg_uri_env(docs, release, None)
    migrate_containers(mutant, release)[0][1]["envFrom"] = [{"secretRef": {"name": f"{release}-secrets"}}]
    return mutant


def with_duplicated_pg_uri_env(docs, release, entry):
    """Copy of rendered docs with `entry` appended after the migrate container's
    YABANIN_PG_URI: two entries of that name, the last one winning."""
    mutant = copy.deepcopy(docs)
    migrate_container(mutant, release)["env"].append(entry)
    return mutant


def with_secret_key(docs, name, key, value):
    """Copy of rendered docs with Secret `name` key `key` holding `value`, or
    removed when None."""
    mutant = copy.deepcopy(docs)
    secret, = [doc for doc in mutant if doc["kind"] == "Secret" and doc["metadata"]["name"] == name]
    if value is None:
        secret["data"].pop(key)
    else:
        secret["data"][key] = base64.b64encode(value).decode("ascii")
    return mutant


def with_migrate_placement(docs, release, target, keep=False):
    """Copy of rendered docs with the migrate container also in pod section
    `target`, in place as well when `keep`."""
    mutant = copy.deepcopy(docs)
    pod = gateway_pod(mutant, release)
    container, = [c for c in pod["initContainers"] if c["name"] == "migrate"]
    pod[target] = pod.get(target, []) + [container]
    if not keep:
        pod["initContainers"].remove(container)
    return mutant


class HelmMigratePgSecretContractTests(unittest.TestCase):
    # (settings under secrets.migration, Secret name, key) the migrate init must read
    EXISTING_SECRETS = (
        ({"existingSecret": "ops-migration-db"}, "ops-migration-db", "pg_uri"),
        ({"existingSecret": "team-a.migration-db", "existingSecretKey": "uri"}, "team-a.migration-db", "uri"),
        ({"existingSecret": "a" * 253, "existingSecretKey": "k" * 253}, "a" * 253, "k" * 253),
    )
    # (settings under secrets.migration, stderr fragment) the render must reject
    REJECTED = (
        ({"existingSecretKey": "uri"}, KEY_THE_RENDERED_SECRET_LACKS),
        ({"existingSecret": "mig-pg-secrets", "existingSecretKey": "uri"}, KEY_THE_RENDERED_SECRET_LACKS),
        ({"existingSecret": "Team-A"}, "- secrets.migration.existingSecret: Does not match pattern"),
        ({"existingSecret": "team_a"}, "- secrets.migration.existingSecret: Does not match pattern"),
        ({"existingSecret": "-team"}, "- secrets.migration.existingSecret: Does not match pattern"),
        ({"existingSecret": "team."}, "- secrets.migration.existingSecret: Does not match pattern"),
        ({"existingSecret": "team a"}, "- secrets.migration.existingSecret: Does not match pattern"),
        ({"existingSecret": "a" * 254}, "- secrets.migration.existingSecret: String length must be less than or equal to 253"),
        ({"existingSecret": 7}, "- secrets.migration.existingSecret: Invalid type. Expected: string, given: integer"),
        ({"existingSecret": "ops-db", "existingSecretKey": ""}, "- secrets.migration.existingSecretKey: Does not match pattern"),
        ({"existingSecret": "ops-db", "existingSecretKey": "pg uri"},
         "- secrets.migration.existingSecretKey: Does not match pattern"),
        ({"existingSecret": "ops-db", "existingSecretKey": "a/b"}, "- secrets.migration.existingSecretKey: Does not match pattern"),
        ({"existingSecret": "ops-db", "existingSecretKey": "k" * 254},
         "- secrets.migration.existingSecretKey: String length must be less than or equal to 253"),
        ({"existingSecret": "ops-db", "existingSecretKey": True},
         "- secrets.migration.existingSecretKey: Invalid type. Expected: string, given: boolean"),
        ([], "- secrets.migration: Invalid type. Expected: object, given: array"),
    )
    # (release, Secret name, key) of a stock render
    STOCK = (RELEASE, f"{RELEASE}-secrets", "pg_uri")
    # Secret keys Kubernetes refuses: "." alone and every key starting with ".."
    KUBERNETES_ILLEGAL_KEYS = (".", "..", "..data", "..pg_uri")
    # Dotted Secret keys Kubernetes accepts
    DOTTED_KEYS = (".pg_uri", "a..b", "pg.uri")

    def test_stock_reads_the_rendered_secret_pg_uri(self):
        for values_file in [None, *sorted(CHART.glob("values-*.yaml"))]:
            for release, uri in PG_URIS.items():
                with self.subTest(values=values_file and values_file.name, release=release):
                    docs = documents(render({"secrets": {"pg_uri": uri}}, release, values_file))
                    assert_migrate_binding(docs, release, f"{release}-secrets", "pg_uri", uri)

    def test_existing_secret_repoints_only_the_migrate_reference(self):
        app_uri = PG_URIS["alpha"]
        stock = documents(render({"secrets": {"pg_uri": app_uri}}))
        for settings, name, key in self.EXISTING_SECRETS:
            with self.subTest(name=name[:24], key=key[:12]):
                docs = documents(render({"secrets": {"pg_uri": app_uri, "migration": settings}}))
                assert_migrate_binding(docs, RELEASE, name, key)
                assert_only_migrate_reference_changed(stock, docs, RELEASE)

    def test_each_release_reads_its_own_existing_secret(self):
        for release in PG_URIS:
            name = f"{release}-migration-db"
            with self.subTest(release=release):
                docs = documents(render(migration({"existingSecret": name}), release))
                assert_migrate_binding(docs, release, name, "pg_uri")

    def test_yaml_ambiguous_names_and_keys_render_as_strings(self):
        for token in YAML_AMBIGUOUS:
            for name, key in ((token, "pg_uri"), ("ops-db", token), (token, token)):
                with self.subTest(name=name, key=key):
                    docs = documents(render(migration({"existingSecret": name, "existingSecretKey": key})))
                    assert_migrate_binding(docs, RELEASE, name, key)
                    assert_ref_strings(docs, RELEASE)

    def test_dotted_keys_render_with_and_without_the_schema(self):
        for key in self.DOTTED_KEYS:
            for skip_schema in (False, True):
                with self.subTest(key=key, skip_schema=skip_schema):
                    settings = migration({"existingSecret": "ops-db", "existingSecretKey": key})
                    docs = documents(render(settings, skip_schema=skip_schema))
                    assert_migrate_binding(docs, RELEASE, "ops-db", key)
                    assert_ref_strings(docs, RELEASE)

    def test_explicit_defaults_render_byte_identical_to_stock(self):
        stock = render({})
        # Helm drops a null key, which must behave like the absent setting.
        for settings in ({"existingSecret": ""}, {"existingSecret": f"{RELEASE}-secrets"},
                         {"existingSecretKey": "pg_uri"}, {}, None):
            with self.subTest(settings=settings):
                self.assertEqual(render(migration(settings)), stock)

    def render_failure(self, settings, skip_schema=False):
        failed = helm(migration(settings), skip_schema=skip_schema)
        self.assertNotEqual(failed.returncode, 0, f"helm template accepted {json.dumps(settings)}")
        return failed.stderr

    def test_invalid_settings_fail_the_render_naming_the_value(self):
        for settings, message in self.REJECTED:
            with self.subTest(settings=settings):
                self.assertIn(message, self.render_failure(settings))

    def test_kubernetes_illegal_keys_fail_with_and_without_the_schema(self):
        for key in self.KUBERNETES_ILLEGAL_KEYS:
            for settings in ({"existingSecretKey": key}, {"existingSecret": "ops-db", "existingSecretKey": key}):
                with self.subTest(settings=settings):
                    self.assertIn("- secrets.migration.existingSecretKey: Does not match pattern",
                                  self.render_failure(settings))
                    self.assertIn(f'secrets.migration.existingSecretKey="{key}" {KEY_KUBERNETES_REJECTS}',
                                  self.render_failure(settings, skip_schema=True))

    def clean_stock(self):
        """A stock render asserted clean first: the premise of every control."""
        uri = PG_URIS["alpha"]
        docs = documents(render({"secrets": {"pg_uri": uri}}))
        assert_migrate_binding(docs, *self.STOCK, uri)
        return docs, uri

    def assert_rejected(self, assertion, docs, reason, label, *arguments):
        """`assertion(docs, *arguments)` must fail naming `reason`."""
        with self.assertRaises(AssertionError, msg=f"negative control {label} passed vacuously") as raised:
            assertion(docs, *arguments)
        self.assertIn(reason, str(raised.exception), f"negative control {label} failed for another reason: {raised.exception}")

    def test_negative_control_env_from_only_shape_fails(self):
        docs, uri = self.clean_stock()
        stock = (*self.STOCK, uri)
        reason = "has no YABANIN_PG_URI secretKeyRef env"
        self.assert_rejected(assert_migrate_binding, with_env_from_only(docs, RELEASE), reason,
                             "envFrom-only (pre-fix) shape", *stock)
        for entry in ({"name": "YABANIN_PG_URI", "value": PG_URIS["alpha"]},
                      {"name": "YABANIN_PG_URI", "valueFrom": {"configMapKeyRef": {"name": "cm", "key": "pg_uri"}}}):
            with self.subTest(entry=entry):
                self.assert_rejected(assert_migrate_binding, with_pg_uri_env(docs, RELEASE, entry), reason,
                                     "non-Secret binding", *stock)
        null_env = copy.deepcopy(docs)
        migrate_containers(null_env, RELEASE)[0][1]["env"] = None
        self.assert_rejected(assert_migrate_binding, null_env, reason, "null env", *stock)

    def test_negative_control_duplicated_pg_uri_env_fails(self):
        docs, uri = self.clean_stock()
        real = {"name": "YABANIN_PG_URI",
                "valueFrom": {"secretKeyRef": {"name": f"{RELEASE}-secrets", "key": "pg_uri"}}}
        for label, entry in (("literal value that would win", {"name": "YABANIN_PG_URI", "value": PG_URIS["beta"]}),
                             ("second copy of the right reference", real)):
            with self.subTest(control=label):
                self.assert_rejected(assert_migrate_binding, with_duplicated_pg_uri_env(docs, RELEASE, entry),
                                     "lists YABANIN_PG_URI 2 times", label, *self.STOCK, uri)

    def test_negative_control_unquoted_reference_fails(self):
        """The pre-fix chart: the same reference without its quotes."""
        for token in YAML_AMBIGUOUS:
            for field in ("name", "key"):
                with self.subTest(field=field, token=token):
                    text = render(migration({"existingSecret": token, "existingSecretKey": token}))
                    quoted = f'{field}: "{token}"'
                    self.assertEqual(text.count(quoted), 1, "premise: the chart quotes the migrate reference")
                    unquoted = documents(text.replace(quoted, f"{field}: {token}"))
                    self.assert_rejected(assert_ref_strings, unquoted, "must be a YAML string",
                                         f"unquoted {field}", RELEASE)
                    self.assert_rejected(assert_migrate_binding, unquoted, "must read Secret",
                                         f"unquoted {field}", RELEASE, token, token)

    def test_negative_control_wrong_reference_fails(self):
        docs, uri = self.clean_stock()
        stock = (*self.STOCK, uri)
        reason = f"must read Secret '{RELEASE}-secrets' key 'pg_uri', got"
        for label, fields in (("other release's Secret", {"name": "other-secrets"}),
                              ("wrong key", {"key": "pg_uri_missing"}),
                              ("removed name", {"name": None}),
                              ("removed key", {"key": None})):
            with self.subTest(control=label):
                self.assert_rejected(assert_migrate_binding, with_migrate_ref(docs, RELEASE, **fields), reason, label, *stock)

    def test_negative_control_other_release_existing_secret_fails(self):
        docs = documents(render(migration({"existingSecret": "alpha-migration-db"}), "alpha"))
        crossed = with_migrate_ref(docs, "alpha", name="beta-migration-db")
        self.assert_rejected(assert_migrate_binding, crossed, "must read Secret 'alpha-migration-db' key 'pg_uri'",
                             "other release's existing Secret", "alpha", "alpha-migration-db", "pg_uri")

    def test_negative_control_optional_reference_fails(self):
        docs, uri = self.clean_stock()
        reason = "must be a required Secret reference"
        for optional in (True, "false"):
            with self.subTest(optional=optional):
                self.assert_rejected(assert_migrate_binding, with_migrate_ref(docs, RELEASE, optional=optional), reason,
                                     "optional reference", *self.STOCK, uri)
        assert_migrate_binding(with_migrate_ref(docs, RELEASE, optional=False), *self.STOCK, uri)

    def test_negative_control_wrong_or_missing_bytes_fail(self):
        docs, uri = self.clean_stock()
        stock = (*self.STOCK, uri)
        name = f"{RELEASE}-secrets"
        for label, value, reason in (("wrong bytes under the right key", PG_URIS["beta"].encode("utf-8"), "decodes to"),
                                     ("deleted producer key", None, "does not carry key 'pg_uri'")):
            with self.subTest(control=label):
                self.assert_rejected(assert_migrate_binding, with_secret_key(docs, name, "pg_uri", value), reason, label, *stock)
        no_secret = [doc for doc in docs if doc["kind"] != "Secret"]
        self.assert_rejected(assert_migrate_binding, no_secret, f"no Secret {name!r} is rendered",
                             "chart renders no Secret", *stock)

    def test_negative_control_unrelated_change_fails(self):
        app_uri = PG_URIS["alpha"]
        stock = documents(render({"secrets": {"pg_uri": app_uri}}))
        docs = documents(render({"secrets": {"pg_uri": app_uri, "migration": {"existingSecret": "ops-migration-db"}}}))
        assert_only_migrate_reference_changed(stock, docs, RELEASE)  # control premise
        reason = "documents other than the migrate reference changed: "
        gateway = copy.deepcopy(docs)
        container, = [c for c in gateway_pod(gateway, RELEASE)["containers"] if c["name"] == "gateway"]
        ref, = [e for e in container["env"] if e["name"] == "YABANIN_PG_URI"]
        ref["valueFrom"]["secretKeyRef"]["name"] = "ops-migration-db"
        self.assert_rejected(assert_only_migrate_reference_changed, gateway, f"{reason}['Deployment/{RELEASE}-gateway']",
                             "app container re-pointed", stock, RELEASE)
        secret = with_secret_key(docs, f"{RELEASE}-secrets", "pg_uri", b"other")
        self.assert_rejected(assert_only_migrate_reference_changed, secret, f"{reason}['Secret/{RELEASE}-secrets']",
                             "chart Secret changed", stock, RELEASE)

    def test_negative_control_misplaced_or_duplicated_migrate_fails(self):
        docs, uri = self.clean_stock()
        stock = (*self.STOCK, uri)
        for label, target, keep, found in (("moved beside the gateway", "containers", False, "['containers']"),
                                           ("listed twice", "initContainers", True, "['initContainers', 'initContainers']"),
                                           ("kept and also beside the gateway", "containers", True,
                                            "['initContainers', 'containers']")):
            with self.subTest(control=label):
                reason = f"'migrate' must run only as an init container of {RELEASE}-gateway; pod sections holding it: {found}"
                self.assert_rejected(assert_migrate_binding, with_migrate_placement(docs, RELEASE, target, keep), reason,
                                     label, *stock)

    def test_missing_migrate_or_gateway_fails_instead_of_passing(self):
        docs, uri = self.clean_stock()
        stock = (*self.STOCK, uri)
        no_migrate = copy.deepcopy(docs)
        gateway_pod(no_migrate, RELEASE)["initContainers"] = []
        self.assert_rejected(assert_migrate_binding, no_migrate, "pod sections holding it: []", "no migrate container", *stock)
        no_gateway = [doc for doc in docs if not (doc["kind"] == "Deployment" and doc["metadata"]["name"] == f"{RELEASE}-gateway")]
        self.assert_rejected(assert_migrate_binding, no_gateway, f"expected one {RELEASE}-gateway Deployment, rendered 0",
                             "no gateway Deployment", *stock)


if __name__ == "__main__":
    unittest.main()
