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
    def test_arithmetic_shift_does_not_hide_a_following_heredoc(self):
        base = "FROM alpine:3.20\nUSER app\n"
        for expr in ("$((1<<2))", "$(((1 + 2) << $((2<<1))))"):
            with self.subTest(expr=expr):
                self.assertEqual(self.docker(base + "RUN echo " + expr), [])
        for marker in ("<<EOF", "<<-EOF", "<<'EOF'", '<<"EOF"'):
            with self.subTest(marker=marker), self.assertRaisesRegex(ValueError, "^unsupported Dockerfile heredoc$"):
                self.docker(base + "RUN echo $((1<<2)); cat " + marker + "\nfixture\nEOF")

    def test_env_literal_dollars_retain_their_quote_context(self):
        base = "FROM scratch\nUSER app\nENV "
        for assignment in ('API_KEY="$supersecret123"', "API_KEY=$fixtureDeploymentToken",
                           '''API_KEY="'$fixtureDeploymentToken'"''', "LABEL='$fixtureDeploymentToken'"):
            with self.subTest(assignment=assignment):
                self.assertEqual(self.docker(base + assignment), [])
        for assignment in ("API_KEY='$supersecret123'", "API_KEY '$fixtureDeploymentToken'",
                           '''NOTE="it's synthetic" API_KEY='$fixtureDeploymentToken' ''',
                           r'API_KEY="\$fixtureDeploymentToken"'):
            with self.subTest(assignment=assignment):
                self.assertEqual(self.docker(base + assignment),
                                 [f"{self.root}/Dockerfile:3 ENV carries an inline secret-shaped value"])

    def test_bom_before_first_instruction_preserves_diagnostics(self):
        self.assertEqual(self.docker("\ufeffFROM scratch\nUSER app"), [])
        self.assertEqual(self.docker("\ufeffFROM image:latest\nUSER app"),
                         [f"{self.root}/Dockerfile:1 image not pinned (image:latest)"])

    def test_signed_uid_not_group_determines_root(self):
        self.assertEqual(self.docker("FROM scratch\nUSER +001:0"), [])
        for user in ("+0", "-0:0", "+000:app", "-000"):
            with self.subTest(user=user):
                self.assertEqual(self.docker("FROM scratch\nUSER " + user),
                                 [f"{self.root}/Dockerfile: no non-root USER declared"])

    def test_numeric_copy_source_is_not_a_base_stage(self):
        builder = "FROM lib:3 AS builder\nUSER 1001\n"
        self.assertEqual(self.docker(builder + "FROM builder\nCOPY --from=0 /a /b"), [])
        self.assertEqual(self.docker(builder + "FROM 0"), [f"{self.root}/Dockerfile:3 image not pinned (0)",
                                                           f"{self.root}/Dockerfile: no non-root USER declared"])
        self.assertEqual(self.docker(builder + "FROM builder\nCOPY --from=2 /a /b"),
                         [f"{self.root}/Dockerfile:4 image not pinned (2)"])
        with self.assertRaisesRegex(ValueError, "^invalid FROM instruction$"):
            self.docker("FROM scratch AS 0\nUSER app\nFROM 0")

    def test_heredoc_operator_must_be_unquoted(self):
        base = "FROM scratch\nUSER app\n"
        self.assertEqual(self.docker(base + '''RUN printf '%s' 'left<<right' "<<EOF"'''), [])
        with self.assertRaisesRegex(ValueError, "^unsupported Dockerfile heredoc$"):
            self.docker(base + "RUN cat <<'EOF'\nbody\nEOF")

    def test_directives_stop_at_first_comment_blank_or_instruction(self):
        for prefix in ("FROM scratch\n", "# ordinary comment\n", "\n"):
            with self.subTest(prefix=prefix):
                self.assertEqual(self.docker(prefix + "# escape=`\n# syntax=custom/frontend\nFROM scratch\nUSER app"), [])
        self.assertEqual(self.docker("# syntax=docker/dockerfile:1\n# escape=\\\nFROM scratch\nUSER app"), [])
        with self.assertRaisesRegex(ValueError, "^line 2: unsupported Dockerfile escape directive$"):
            self.docker("# syntax=docker/dockerfile:1\n# escape=`\nFROM scratch\nUSER app")
        with self.assertRaisesRegex(ValueError, "^line 1: unsupported Dockerfile syntax directive$"):
            self.docker("# syntax=custom/frontend\nFROM scratch\nUSER app")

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
    def test_nested_default_and_alternate_published_ports(self):
        service = "services:\n  app:\n    image: web:2\n    ports:\n      - "
        for form in ("'127.0.0.1:%s:81'", "{host_ip: 127.0.0.1, target: 81, published: '%s'}"):
            with self.subTest(form=form):
                self.assertEqual(self.compose(service + form % "${PORT:-${BACKUP:-7272}}"), [])
            for expression in ("${PORT:+7272}", "${PORT+7272}", "${PORT:-${BACKUP:+7272}}", "${PORT:-${BACKUP:-0}}"):
                with self.subTest(form=form, expression=expression):
                    self.assertEqual(self.compose(service + form % expression),
                                     [f"{self.root}/docker-compose.yml:services.app.ports "
                                      "port published without an explicit host bind"])

    def test_nested_credentials_distinguish_names_from_literal_operands(self):
        service = "services:\n  app:\n    image: web:2\n    environment:\n      API_KEY: "
        self.assertEqual(self.compose(service + "${DEPLOYMENT_PRIMARY:-${DEPLOYMENT_BACKUP:+$DEPLOYMENT_TOKEN}}"), [])
        self.assertEqual(self.compose(service + "${DEPLOYMENT_PRIMARY:-${DEPLOYMENT_BACKUP:+abcdefghijklmnop}}"),
                         [f"{self.root}/docker-compose.yml:services.app.environment inline secret-shaped value"])
        with self.assertRaisesRegex(ValueError, "^unterminated variable interpolation$"):
            self.compose(service + "${DEPLOYMENT_PRIMARY:-${DEPLOYMENT_BACKUP}")

    def test_typed_yaml_scalars_cannot_establish_build_provenance(self):
        service = "services:\n  app:\n    image: sample:latest\n    build: "
        values = ("0b10", "1_000", "123", "1.25", ".inf", "2e3", "2026-12-06", "true", "[src]", "null")
        for form in ("%s", "{context: %s}", "{dockerfile_inline: %s}"):
            for value in values:
                with self.subTest(form=form, value=value), self.assertRaisesRegex(ValueError, "^expected build context or mapping$"):
                    self.compose(service + form % value)
        for form in ("%s", "{context: %s}"):
            with self.subTest(form=form):
                self.assertEqual(self.compose(service + form % '"0b10"'), [])
        # A quoted inline Dockerfile is a usable declaration whose text is read as a Dockerfile.
        with self.assertRaisesRegex(ValueError,
                                    r"^services\.app\.build\.dockerfile_inline: line 1: invalid Dockerfile instruction$"):
            self.compose(service + '{dockerfile_inline: "0b10"}')
        self.assertEqual(self.compose(service + "{dockerfile_inline: 'FROM scratch'}"),
                         [f"{self.root}/docker-compose.yml:services.app.build.dockerfile_inline: "
                          "no non-root USER declared"])
        for build in ("{dockerfile_inline: 'FROM scratch', dockerfile: Dockerfile}", "{args: {N: 1}}"):
            with self.subTest(build=build), self.assertRaisesRegex(ValueError, "^expected build context or mapping$"):
                self.compose(service + build)

    def test_inline_dockerfile_takes_the_dockerfile_checks(self):
        service = "services:\n  app:\n    image: sample:latest\n    build:\n      dockerfile_inline: |\n"
        where = f"{self.root}/docker-compose.yml:services.app.build.dockerfile_inline"

        def compose(inline):
            return self.compose(service + "".join("        " + line + "\n" for line in inline))

        self.assertEqual(compose(["FROM lib:1.2 AS builder", "USER 1001", "FROM scratch", "USER 1001",
                                  "COPY --from=builder /a /b"]), [])
        for inline, issue in ((["FROM lib:latest", "USER 1001"], f"{where}:1 image not pinned (lib:latest)"),
                              (["FROM scratch", "COPY --from=helper:latest /a /b", "USER 1001"],
                               f"{where}:2 image not pinned (helper:latest)"),
                              (["FROM scratch", "USER 1001", "ENV API_KEY=abcdefghijklmnop"],
                               f"{where}:3 ENV carries an inline secret-shaped value"),
                              (["FROM scratch"], f"{where}: no non-root USER declared"),
                              (["FROM scratch", "USER app", "USER root"], f"{where}: no non-root USER declared")):
            with self.subTest(inline=inline):
                self.assertEqual(compose(inline), [issue])

    def test_inline_dockerfile_must_be_a_dockerfile_the_scanner_can_read(self):
        service = "services:\n  app:\n    image: sample:latest\n    build: "
        # A YAML double-quoted scalar carries the line breaks an inline Dockerfile is written with.
        for inline, error in (('"ENV x=y"', "ENV before FROM"),
                              ('"# empty"', "missing FROM instruction"),
                              ('"FROM scratch\\nBAD xxx"', "line 2: invalid Dockerfile instruction"),
                              ('"FROM scratch\\nRUN cat <<EOF"', "unsupported Dockerfile heredoc")):
            with self.subTest(inline=inline), self.assertRaisesRegex(
                    ValueError, "^services\\.app\\.build\\.dockerfile_inline: " + error + "$"):
                self.compose(service + "{dockerfile_inline: " + inline + "}")
        path = self.write("docker-compose.yml", service + '{dockerfile_inline: "# empty"}')
        self.assertEqual(self.cli("--root", self.root),
                         (2, "", f"scanner error: {path}: services.app.build.dockerfile_inline: missing FROM instruction\n"))

    def test_build_exception_requires_usable_declaration(self):
        template = ("services:\n  consumer: {image: local:latest}\n"
                    "  producer:\n    image: local:latest\n    build: ")
        for build in (".", "'null'", "{context: ., args: {N: 1}}", "{dockerfile: Dockerfile.dev}"):
            with self.subTest(build=build):
                self.assertEqual(self.compose(template + build), [])
        for build in ("NULL", "Null", "~", "", "'  '", "false", "123", "[]", "{}", "{context: []}",
                      "{context: NULL}", "{context: true}", "{dockerfile: []}", "{context: ., args: 1}", "{typo: .}"):
            with self.subTest(build=build), self.assertRaisesRegex(ValueError, "^expected build context or mapping$"):
                self.compose(template + build)

    def test_build_only_is_distinct_from_explicit_null_image(self):
        self.assertEqual(self.compose("services: {app: {build: .}}"), [])
        with self.assertRaisesRegex(ValueError, "^expected image string$"):
            self.compose("services: {app: {build: ., image: null}}")

    def test_literal_port_defaults_in_both_syntaxes(self):
        service = "services:\n  app:\n    image: lib:1\n    ports:\n      - "
        for pattern in ("'%s:80'", "{target: 80, published: '%s'}"):
            for value in ("${HOST_PORT:-8080}", "${HOST_PORT-8080}"):
                with self.subTest(pattern=pattern, value=value):
                    self.assertEqual(self.compose(service + pattern % value), [])
            for value in ("${HOST_PORT:-0}", "${HOST_PORT-0}", "${HOST_PORT-}", "$${HOST_PORT:-8080}", "${HOST_PORT}"):
                with self.subTest(pattern=pattern, value=value):
                    self.assertEqual(self.compose(service + pattern % value),
                                     [f"{self.root}/docker-compose.yml:services.app.ports "
                                      "port published without an explicit host bind"])

    def test_literal_dollar_does_not_start_an_interpolation(self):
        service = "services:\n  app:\n    image: lib:1\n    environment:\n      API_KEY: "
        for value in ("$abcdefghijklmnop", "${DEPLOY_KEY:?required}", "$$abcdefghijklmno"):
            with self.subTest(value=value):
                self.assertEqual(self.compose(service + value), [])
        for value in ("$$abcdefghijklmnop", "${DEPLOY_KEY:-$$abcdefghijklmnop}", "$${abcdefghijklmnop}"):
            with self.subTest(value=value):
                self.assertEqual(self.compose(service + value),
                                 [f"{self.root}/docker-compose.yml:services.app.environment inline secret-shaped value"])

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
    def test_port_and_env_findings_do_not_disclose_the_literal(self):
        docker = self.write("Dockerfile", "\ufeffFROM scratch\nUSER app\nRUN echo $((1<<2))\nENV TOKEN='$fixtureCredential'")
        compose = self.write("docker-compose.yml", "services:\n  app:\n    image: web:1\n"
                             "    ports: ['127.0.0.1:${PORT:+7272}:81']")
        self.assertEqual(self.cli("--root", self.root), (1, "container/config policy: 2 issue(s)\n"
                         f"  {docker}:4 ENV carries an inline secret-shaped value\n"
                         f"  {compose}:services.app.ports port published without an explicit host bind\n", ""))

    def test_links_are_rejected_even_with_a_regular_artifact(self):
        good = self.write("scan/Dockerfile", "FROM scratch\nUSER app")
        root = good.parent
        self.assertEqual(self.cli("--root", root), (0, PASS, ""))
        path = root / "Dockerfile.other"
        path.symlink_to("../outside")
        for content in ("FROM scratch\nUSER app", "FROM lib:latest\nUSER root"):
            self.write("outside", content)
            with self.subTest(content=content):
                self.assertEqual(self.cli("--root", root), (2, "", f"scanner error: {path}: input is a symlink\n"))
        path.unlink()
        self.write("sibling/Dockerfile", "FROM lib:latest\nUSER root")
        (root / "other").symlink_to("../sibling", target_is_directory=True)
        self.assertEqual(self.cli("--root", root), (2, "", f"scanner error: {root}: directory is a symlink: other\n"))
        alias = root / "other"
        self.assertEqual(self.cli("--root", alias), (2, "", f"scanner error: {alias}: scan root traverses a symlink\n"))

    def test_include_and_extends_cannot_hide_unscanned_service_fields(self):
        self.write("other.yml", "services: {base: {image: lib:latest, ports: [80]}}")
        safe = "services: {app: {image: lib:1}}"
        path = self.write("docker-compose.yml", "x-template: {extends: base, include: other.yml}\n" + safe)
        self.assertEqual(self.cli("--root", self.root), (0, PASS, ""))
        for text, error in (("include: [other.yml]\n" + safe, "unsupported Compose include"),
                            ("services: {app: {image: lib:1, extends: {file: other.yml, service: base}}}",
                             "unsupported Compose extends"),
                            ("services: {app: {extends: base}, base: {image: lib:1}}", "unsupported Compose extends")):
            self.write("docker-compose.yml", text)
            with self.subTest(text=text):
                self.assertEqual(self.cli("--root", self.root), (2, "", f"scanner error: {path}: {error}\n"))

    def test_default_root_real_artifacts(self):
        self.assertEqual(self.cli(), (0, PASS, ""))

    def test_clean_fixture_and_exact_directory_exclusions(self):
        self.write("Dockerfile.runtime", "FROM scratch\nUSER nobody\n")
        self.write("build/Dockerfile", "ignored")
        self.write("node_modules/docker-compose.yml", "ignored")
        self.write("node_modules/foo/Dockerfile", "ignored")
        self.write("deploy/docker-compose.dev.yaml", "services: {app: {build: .}}")
        self.assertEqual(self.cli("--root", self.root), (0, PASS, ""))

    def test_documented_root_venv_is_not_a_source_input(self):
        self.write("Dockerfile", "FROM scratch\nUSER app")
        venv = self.root / ".venv"
        (venv / "lib" / "python3.12" / "site-packages").mkdir(parents=True)
        # python -m venv links lib64 to lib where the platform has both.
        (venv / "lib64").symlink_to("lib", target_is_directory=True)
        (venv / "bin").mkdir()
        (venv / "bin" / "python").symlink_to(sys.executable)
        self.write(".venv/pyvenv.cfg", "home = /usr\n")
        self.write(".venv/Dockerfile", "FROM lib:latest\nUSER root")
        self.write(".venv/lib/python3.12/site-packages/docker-compose.yml", "services: {app: {image: lib:latest}}")
        self.assertEqual(self.cli("--root", self.root), (0, PASS, ""))

    def test_venv_exemption_is_the_documented_root_only(self):
        self.write("Dockerfile", "FROM scratch\nUSER app")
        nested = self.root / "tool" / ".venv"
        (nested / "lib").mkdir(parents=True)
        (nested / "lib64").symlink_to("lib", target_is_directory=True)
        self.assertEqual(self.cli("--root", self.root), (2, "", f"scanner error: {self.root}: directory is a symlink: lib64\n"))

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
        self.assertEqual(self.cli("--root", self.root), (2, "", f"scanner error: {path}: input is a symlink\n"))
        self.assertEqual(self.cli("--root", missing),
                         (2, "", f"scanner error: {missing}: [Errno 2] No such file or directory: '{missing}'\n"))


if __name__ == "__main__":
    unittest.main()
