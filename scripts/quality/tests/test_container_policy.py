import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import container_policy as policy


SCRIPT = Path(__file__).resolve().parents[1] / "container_policy.py"
PASS = "container/config policy: 0 issue(s)\n"
DIGEST = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"


class PolicyFixture(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")
        return path

    def docker(self, text):
        return policy.check_dockerfile(self.write("Dockerfile", text))

    def compose(self, text):
        return policy.check_compose(self.write("docker-compose.yml", text))

    def cli(self, *args):
        proc = subprocess.run([sys.executable, "-B", str(SCRIPT), *args], cwd=self.root,
                              text=True, capture_output=True, timeout=30, check=False)
        return proc.returncode, proc.stdout, proc.stderr


class DockerfileTests(PolicyFixture):
    def test_stage_inheritance_and_literal_image_pins(self):
        text = (f"FROM --platform=linux/amd64 registry:5000/lib@{DIGEST} AS base\n"
                "uSeR\t1001:0\nfrom base AS runtime\n"
                "COPY --from=0 /src /dst\nRUN echo registry:latest\n"
                "# ENV TOKEN=not-a-real-secret-value\n")
        self.assertEqual(self.docker(text), [])

    def test_runtime_user_is_effective_last_user(self):
        for user in ("", "USER root", "user\t0:staff", "USER root:staff", "USER 000", "USER ${UID}"):
            with self.subTest(user=user):
                text = "FROM scratch AS builder\nUSER 1001\nFROM scratch\n" + user
                self.assertEqual(self.docker(text), [f"{self.root}/Dockerfile: no non-root USER declared"])
        self.assertEqual(self.docker("FROM scratch\nUSER app\nUSER root\n"),
                         [f"{self.root}/Dockerfile: no non-root USER declared"])

    def test_image_pin_every_stage_and_external_source(self):
        for op, image in (("FROM", "registry:5000/team/build"), ("FROM", "lib:latest"),
                          ("COPY --from=", "helper:latest"), ("RUN --mount=from=", "helper:latest")):
            with self.subTest(op=op, image=image):
                instruction = f"FROM {image} AS build" if op == "FROM" else f"{op}{image} /a /b"
                text = f"FROM scratch\n{instruction}\nFROM lib:latest-fix\nUSER app\n"
                self.assertEqual(self.docker(text), [f"{self.root}/Dockerfile:2 image not pinned ({image})"])

    def test_continuations_preserve_tokens_and_instruction_location(self):
        self.assertEqual(self.docker("from lib:lat\\\n# source note\nest\nuser \\\n  app\n"),
                         [f"{self.root}/Dockerfile:1 image not pinned (lib:latest)"])

    def test_env_forms_and_secret_threshold(self):
        clean = "FROM scratch\nUSER app\nENV PASSword=abcdefghijklmno TOKEN=${TOKEN_FROM_RUNTIME}\n"
        self.assertEqual(self.docker(clean), [])
        for assignment in ("TOKEN abcdefghijklmnop", "Api-Key='abcdefghijklmnop'",
                           "ORG_SECRET=abcdefghijklmnop OTHER=${OTHER}",
                           "label=example \\\n  PRIVATE_KEY=abcdefghijklmnop"):
            with self.subTest(assignment=assignment):
                self.assertEqual(self.docker(clean + "eNv " + assignment),
                                 [f"{self.root}/Dockerfile:4 ENV carries an inline secret-shaped value"])

    def test_malformed_or_unsupported_dockerfile(self):
        for text, error in (("# empty", "missing FROM instruction"), ("USER app", "USER before FROM"),
                            ("FROM lib:2 AS", "invalid FROM instruction"),
                            ("FROM scratch\nUSER", "line 2: invalid Dockerfile instruction"),
                            ("FROM scratch\nBAD xxx", "line 2: invalid Dockerfile instruction"),
                            ("FROM scratch\nENV TOKEN", "missing ENV value"),
                            ("FROM scratch\nENV x=y z", "invalid ENV assignment"),
                            ("FROM scratch\nUSER \\", "line 2: unfinished Dockerfile continuation"),
                            ("FROM scratch\nRUN <<EOF", "unsupported Dockerfile heredoc"),
                            ("FROM scratch\nONBUILD USER root", "unsupported ONBUILD instruction"),
                            ("# escape=`", "line 1: unsupported Dockerfile escape directive")):
            with self.subTest(text=text), self.assertRaises(ValueError) as raised:
                self.docker(text)
            self.assertEqual(str(raised.exception), error)


class ComposeTests(PolicyFixture):
    def test_local_outputs_in_either_order_and_header_retags(self):
        text = ("# policy-local-images: other, mirror\nservices:\n"
                "    first: {image: 'one:latest', build: .}\n"
                "    second: {build: {context: .}, image: two:latest}\n"
                "    consumer: {image: one:latest}\n    another: {image: two:latest}\n"
                "    retag: {image: other:latest}\n    also: {image: mirror:latest}\n"
                "    only_build: {build: .}\n")
        self.assertEqual(self.compose(text), [])

    def test_third_party_must_have_concrete_tag_or_digest(self):
        for image in ("vendor", "registry:5000/vendor", "vendor:latest", "vendor@sha256:bad",
                      "vendor:${TAG}", f"vendor:latest@{DIGEST}"):
            with self.subTest(image=image):
                text = "services: {app: {image: '%s'}}" % image
                self.assertEqual(self.compose(text), [f"{self.root}/docker-compose.yml:services.app.image "
                                                      f"third-party image not pinned ({image})"])
        for image in ("vendor:latest-patch", "vendor:1.0", "registry:5000/vendor@" + DIGEST):
            with self.subTest(image=image):
                self.assertEqual(self.compose(f"services:\n  app: {{image: '{image}'}} # old:latest"), [])

    def test_local_exception_needs_actual_build_or_header_declaration(self):
        text = ("services:\n  builder: {image: vendor:v2, build: .}\n  app:\n"
                "    command: |\n      # policy-local-images: vendor\n"
                "    labels: {build: .}\n    image: vendor:latest\n"
                "volumes: {app: {labels: {build: .}}}\n")
        self.assertEqual(self.compose(text), [f"{self.root}/docker-compose.yml:services.app.image "
                                              "third-party image not pinned (vendor:latest)"])

    def test_environment_list_and_mapping(self):
        service = "services:\n  app:\n    image: lib:1\n    environment: "
        for env in ("{API_KEY: '${RUNTIME_API_KEY}', TOKEN: abcdefghijklmno}",
                    "['TOKEN', 'note=example', 'PRIVATE_KEY=${KEY:?must_supply_a_key}']"):
            with self.subTest(env=env):
                self.assertEqual(self.compose(service + env), [])
        for env in ("{'API_KEY': abcdefghijklmnop, name: '${VAR}'}", "['TOKEN=abcdefghijklmnop']",
                    "{PASSWORD: abcdefghijklmnop} # example ${VAR}",
                    "{APP_SECRET: '${VALUE:-abcdefghijklmnop}'}", "{private-key: 'example-abcdefghijklmno'}"):
            with self.subTest(env=env):
                self.assertEqual(self.compose(service + env),
                                 [f"{self.root}/docker-compose.yml:services.app.environment inline secret-shaped value"])

    def test_only_published_ports_require_an_explicit_host_port(self):
        service = "services:\n  app:\n    image: lib:1\n    expose: [53]\n    ports: "
        for ports in ("[10:20]", "['[::1]:8080:80/tcp', '8053:53/udp']",
                      "['127.0.0.1:${HOST_PORT:-8080}:80']", "[{target: 80, published: '8080'}]"):
            with self.subTest(ports=ports):
                self.assertEqual(self.compose(service + ports), [])
        for ports in ("[1]", "['53/udp'] # DNS", "['8000-8002']", "['127.0.0.1::80']",
                      "['${PORT:-80}']", "['0:80']", "[{target: 80}]", "[{target: 80, published: 0}]"):
            with self.subTest(ports=ports):
                self.assertEqual(self.compose(service + ports),
                                 [f"{self.root}/docker-compose.yml:services.app.ports "
                                  "port published without an explicit host bind"])

    def test_malformed_services_and_policy_fields(self):
        for service, error in (("[]", "expected service mapping"), ("{}", "service requires image or build"),
                               ("{image: []}", "expected image string"),
                               ("{image: vendor:latest, build: null}", "expected build context or mapping"),
                               ("{build: ., environment: bad}", "expected environment mapping or list"),
                               ("{build: ., environment: [{}]}", "expected environment assignments"),
                               ("{build: ., ports: 80}", "expected ports list"),
                               ("{build: ., ports: [[]]}", "expected port string or mapping"),
                               ("{build: ., ports: [{published: 80}]}", "port mapping requires target")):
            with self.subTest(service=service), self.assertRaises(ValueError) as raised:
                self.compose("services:\n  app: " + service)
            self.assertEqual(str(raised.exception), error)


class PolicyCliTests(PolicyFixture):
    def test_default_root_real_artifacts(self):
        self.assertEqual(self.cli(), (0, PASS, ""))

    def test_clean_fixture_and_exact_directory_exclusions(self):
        self.write("Dockerfile.runtime", "FROM scratch\nUSER nobody\n")
        self.write("build/Dockerfile", "ignored")
        self.write("node_modules/docker-compose.yml", "ignored")
        self.write("node_modules/foo/Dockerfile", "ignored")
        self.write("deploy/docker-compose.dev.yaml", "services: {app: {build: .}}")
        self.assertEqual(self.cli("--root", self.root), (0, PASS, ""))

    def test_all_findings_and_file_local_exception(self):
        self.write("docker-compose.yml", "# policy-local-images: vendor\nservices: {app: {image: vendor:latest}}")
        self.write("build/docker-compose.dev.yaml", "services: {app: {image: vendor:latest}}")
        self.write("not_node_modules/Dockerfile.prod", "FROM scratch\nENV API_KEY abcdefghijklmnop\nUSER 0")
        self.assertEqual(self.cli("--root", self.root), (1,
                         "container/config policy: 3 issue(s)\n"
                         f"  {self.root}/build/docker-compose.dev.yaml:services.app.image "
                         "third-party image not pinned (vendor:latest)\n"
                         f"  {self.root}/not_node_modules/Dockerfile.prod:2 ENV carries an inline secret-shaped value\n"
                         f"  {self.root}/not_node_modules/Dockerfile.prod: no non-root USER declared\n", ""))

    def test_yaml_parse_errors_do_not_pass_or_echo_values(self):
        for text, error in (("services: [abcdefghijklmnop", "invalid or multi-document Compose YAML"),
                            ("services: {app: {build: .}}\n---\nservices: {}", "invalid or multi-document Compose YAML"),
                            ("services: {app: {image: a:latest, image: a:1}}", "duplicate YAML key"),
                            ("services: {app: {<<: {build: .}}}", "unsupported YAML merge key"),
                            ("services: {app: !unknown {build: .}}", "unsupported YAML tag"),
                            ("networks: {}", "expected nonempty services mapping")):
            path = self.write("docker-compose.yml", text)
            with self.subTest(error=error):
                self.assertEqual(self.cli("--root", self.root), (2, "", f"scanner error: {path}: {error}\n"))

    def test_empty_root_missing_file_and_missing_root(self):
        self.assertEqual(self.cli("--root", self.root),
                         (2, "", f"scanner error: {self.root}: no Dockerfile or Compose inputs found\n"))
        path = self.root / "Dockerfile"
        missing = self.root / "missing"
        path.symlink_to(missing)
        self.assertEqual(self.cli("--root", self.root), (2, "", f"scanner error: {path}: input is not a regular file\n"))
        self.assertEqual(self.cli("--root", missing),
                         (2, "", f"scanner error: {missing}: [Errno 2] No such file or directory: '{missing}'\n"))


if __name__ == "__main__":
    unittest.main()
