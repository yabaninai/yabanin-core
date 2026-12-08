"""Client-only regression: python3 scripts/helm_region_operator_values_test.py (Helm + PyYAML)."""
import base64
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
CHART = "deploy/helm/yabanin"
EU = CHART + "/values-eu.yaml"
OPERATOR = "docs/examples/region-operator-values.yaml"
IMAGE = "registry.example.invalid/yabanin/core:eu-render-only"
RUNTIME = "eu-demo-secrets"
MARKERS = {
    "pg_uri": "NOT-A-RUNTIME-URI",
    "cache_hmac_secret": "NOT-A-CACHE-KEY",
    "encryption_key": "NOT-AN-ENCRYPTION-KEY",
    "session_key": "NOT-A-SESSION-KEY",
    "kms_local_key": "NOT-A-KMS-KEY",
}


def render(values=(EU, OPERATOR), *overrides):
    args = ["helm", "template", "eu-demo", CHART, "--namespace", "yabanin-eu"]
    for path in values:
        args.extend(["-f", path])
    with tempfile.TemporaryDirectory() as home:
        env = {"PATH": os.environ["PATH"], "HOME": home}
        manifests = subprocess.check_output([*args, *overrides], cwd=ROOT, env=env, text=True)
    return {(doc["kind"], doc["metadata"]["name"]): doc for doc in yaml.safe_load_all(manifests) if doc}


def named(items, name):
    match, = (item for item in items if item["name"] == name)
    return match


def pod(docs, service):
    return docs["Deployment", "eu-demo-" + service]["spec"]["template"]["spec"]


class OperatorRender(unittest.TestCase):
    def assert_config(self, docs):
        cm = docs["ConfigMap", "eu-demo-config"]
        data = cm["data"]
        self.assertEqual(set(data), {"config.yaml"})
        self.assertNotIn("binaryData", cm)
        text = data["config.yaml"]
        self.assertNotRegex(text, r"(?i)postgres(?:ql)?://|\bpg_uri\b", "database URI in ConfigMap")
        for marker in MARKERS.values():
            self.assertNotIn(marker, text)
            self.assertNotIn(base64.b64encode(marker.encode()).decode(), text)
        gateway = yaml.safe_load(text)["gateway"]
        self.assertEqual(gateway["region"], "eu", "ConfigMap region")
        self.assertEqual(gateway["home_region"], "DE")
        self.assertEqual(gateway["kms_provider"], "local")
        self.assertEqual(gateway.get("redis_addr"), "redis.eu.example.invalid:6379", "gateway Redis address")
        self.assertNotIn("cache_hmac_secret", gateway)

    def assert_images(self, docs):
        for workload, section, name in (("gateway", "initContainers", "migrate"),
                                        ("gateway", "containers", "gateway"),
                                        ("admin", "containers", "admin"), ("mcp", "containers", "mcp")):
            self.assertEqual(named(pod(docs, workload)[section], name)["image"], IMAGE, name + " image")

    def assert_secret_ref(self, container, variable, secret, key):
        self.assertEqual(named(container["env"], variable), {
            "name": variable, "valueFrom": {"secretKeyRef": {"name": secret, "key": key}},
        }, container["name"] + " " + variable)

    def assert_bindings(self, docs):
        gateway_pod = pod(docs, "gateway")
        gateway = named(gateway_pod["containers"], "gateway")
        migrate = named(gateway_pod["initContainers"], "migrate")
        admin = named(pod(docs, "admin")["containers"], "admin")
        self.assert_secret_ref(migrate, "YABANIN_PG_URI", "eu-schema-owner", "owner_uri")
        self.assert_secret_ref(gateway, "YABANIN_PG_URI", RUNTIME, "pg_uri")
        self.assert_secret_ref(admin, "YABANIN_PG_URI", RUNTIME, "pg_uri")
        self.assert_secret_ref(gateway, "YABANIN_KMS_LOCAL_KEY", RUNTIME, "kms_local_key")
        self.assert_secret_ref(gateway, "YABANIN_CACHE_HMAC_SECRET", RUNTIME, "cache_hmac_secret")
        self.assert_secret_ref(gateway, "YABANIN_ENCRYPTION_KEY", RUNTIME, "encryption_key")
        self.assert_secret_ref(admin, "YABANIN_SESSION_KEY", RUNTIME, "session_key")
        self.assertNotIn(("Secret", "eu-schema-owner"), docs)
        self.assertEqual(docs["Secret", RUNTIME]["data"], {
            key: base64.b64encode(marker.encode()).decode() for key, marker in MARKERS.items()
        })

    def test_eu_operator_render(self):
        docs = render()
        self.assert_images(docs)
        self.assert_bindings(docs)
        self.assert_config(docs)
        gateway_pod = pod(docs, "gateway")
        gateway = named(gateway_pod["containers"], "gateway")
        migrate = named(gateway_pod["initContainers"], "migrate")
        self.assertEqual(named(migrate["env"], "YABANIN_REGION")["value"], "eu")
        self.assertEqual(named(gateway["env"], "YABANIN_REGION")["value"], "eu")
        self.assertEqual(named(gateway["env"], "YABANIN_HOME_REGION")["value"], "DE")
        self.assertEqual(named(gateway_pod["volumes"], "config")["configMap"]["name"], "eu-demo-config")
        mount = named(gateway["volumeMounts"], "config")
        self.assertEqual(mount["subPath"], "config.yaml")
        self.assertEqual(mount["mountPath"], named(gateway["env"], "YABANIN_CONFIG")["value"])

    def test_wrong_overlay_or_order_fails(self):
        with self.assertRaisesRegex(AssertionError, "ConfigMap region"):
            self.assert_config(render((CHART + "/values-in.yaml", OPERATOR)))
        with self.assertRaisesRegex(AssertionError, "migrate image"):
            self.assert_images(render((OPERATOR, EU)))

    def test_incorrect_or_sensitive_config_fails(self):
        for setting, diagnostic in (("gateway.redis_addr=,gateway.regions.eu.redis_addr=redis.eu.example.invalid:6379",
                                     "gateway Redis address"),
                                    ("gateway.cache_hmac_secret=", "cache_hmac_secret"),
                                    ("gateway.regions.eu.pg_uri=postgresql://db.invalid", "database URI in ConfigMap"),
                                    ("admin.password=NOT-A-SESSION-KEY", "NOT-A-SESSION-KEY")):
            with self.subTest(setting=setting), self.assertRaisesRegex(AssertionError, diagnostic):
                self.assert_config(render((EU, OPERATOR), "--set-string", setting))

    def test_wrong_migration_login_or_key_fails(self):
        for secret in ("eu-demo-secrets", "eu-schema-owner"):
            override = f"secrets.migration.existingSecret={secret},secrets.migration.existingSecretKey=pg_uri"
            with self.subTest(secret=secret), self.assertRaisesRegex(AssertionError, "migrate YABANIN_PG_URI"):
                self.assert_bindings(render((EU, OPERATOR), "--set-string", override))


if __name__ == "__main__":
    unittest.main()
