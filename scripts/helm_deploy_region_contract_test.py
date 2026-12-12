"""Rendered-chart contract gate: `make deploy` REGION/VERSION reach the manifests.

P1 for each shipped region and a distinct tag, the helm arguments printed by
   `make -n deploy` render the migrate init container, gateway, admin and mcp
   at that tag with the requested region, its home-region label, region labels
   and the gateway config file. The default request stays sg/latest and a tag
   that spells null stays literal.
P2 each shipped regional overlay renders its own region and home-region label.
P3 a pod section rendered as YAML null schedules nothing (empty where no
   container is expected, a placement failure where it hides one); any other
   non-list is reported with its type instead of a TypeError.
N1 an unknown or crafted REGION stops the recipe before any helm command.
N2/N3 known-red: the pre-fix recipe arguments (tier image keys the chart never
   read, with and without the tag) must fail the same P1 comparison.
N4 a container in the wrong pod section (migrate beside the gateway, or a
   service as an init container) must fail naming the placement.
N5 a container placed twice (migrate also beside the gateway, or listed twice
   in its own section) must fail naming both placements.

The recipe is only ever printed by `make -n` and replayed through
`helm template`; nothing is installed or contacted.

Usage: python3 scripts/helm_deploy_region_contract_test.py  (from repo root; make + helm required)
"""
from pathlib import Path
import copy
import os
import re
import shlex
import subprocess
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "deploy/helm/yabanin"
CHART_ARGUMENT = "deploy/helm/yabanin/"
RELEASE = "yabanin"

# Hand-counted oracle: home-region label of each shipped region, and one
# distinct tag per region.
HOME_REGIONS = {"sg": "SG", "eu": "DE", "in": "IN"}
TAGS = {"sg": "v0.0.0-region-sg", "eu": "1.10", "in": "v0.0.0-region-in"}
# Plain --set drops a key whose value parses as null; the tag must stay literal.
NULL_TAG = "null"
# REGION spellings that must fail the allowlist: a forged list entry, a name
# padded with whitespace or another word, a wildcard, appended shell syntax.
CRAFTED_REGIONS = ("sg=SG; ;eu", "sg=SG; ;eu=DE; ;in", "sg=SG", "eu=DE in", "sg eu", "%g",
                   "sg ", "sg\t", "sg\n", "sg;id", "sg|id", "sg&&id", "sg`id`")

POD_SECTIONS = ("initContainers", "containers")
# container name -> (pod section it must run in, deployment suffix under RELEASE,
# region env names it must carry)
SELECTED_CONTAINERS = {
    "migrate": ("initContainers", "gateway", ("YABANIN_REGION",)),
    "gateway": ("containers", "gateway", ("YABANIN_REGION", "YABANIN_HOME_REGION")),
    "admin": ("containers", "admin", ()),
    "mcp": ("containers", "mcp", ()),
}
# Rendered field -> which part of the request it must carry.
FIELD_SOURCE = {
    **dict.fromkeys(("migrate.image", "gateway.image", "admin.image", "mcp.image"), "version"),
    "migrate.YABANIN_REGION": "region", "gateway.YABANIN_REGION": "region",
    "gateway.YABANIN_HOME_REGION": "home",
    "Service region label": "region", "Deployment region label": "region",
    "pod template region label": "region",
    "config.yaml gateway.region": "region", "config.yaml gateway.home_region": "home",
}
IMAGE_FIELDS = {field for field, source in FIELD_SOURCE.items() if source == "version"}
REGION_FIELDS = set(FIELD_SOURCE) - IMAGE_FIELDS

# Recipe flags that change rendered manifests and may be replayed by `helm template`.
VALUE_FLAGS = ("--set", "--set-string", "-f", "--values", "--namespace")
BARE_FLAGS = ("--create-namespace",)

# The recipe before this contract: tier image keys the chart never read, and
# REGION never passed to helm.
PRE_FIX_RECIPE_ARGUMENTS = (
    CHART_ARGUMENT, "--set", "gateway.image.tag={version}", "--set", "loggerd.image.tag={version}",
    "--set", "admin.image.tag={version}", "--namespace", "yabanin", "--create-namespace", "--wait",
)


def shipped_regions():
    return sorted(path.stem.removeprefix("values-") for path in CHART.glob("values-*.yaml"))


def make_deploy_dry_run(request, *, env=None):
    """Non-executing `make -n deploy`: the recipe is printed, never run."""
    return subprocess.run(["make", "-n", "deploy", *request], cwd=ROOT, env=env, text=True, capture_output=True)


def deploy_helm_arguments(region, version):
    """Arguments of the single helm upgrade in the deploy recipe."""
    request = [f"{name}={value}" for name, value in (("REGION", region), ("VERSION", version)) if value is not None]
    dry = make_deploy_dry_run(request)
    if dry.returncode != 0:
        raise AssertionError(f"make -n deploy {' '.join(request)} exited {dry.returncode}: {dry.stderr.strip()}")
    helm_lines = [line for line in dry.stdout.replace("\\\n", " ").splitlines() if line.startswith("helm ")]
    if len(helm_lines) != 1:
        raise AssertionError(f"expected one helm command in the deploy recipe, found {len(helm_lines)}")
    command = shlex.split(helm_lines[0])
    if command[:4] != ["helm", "upgrade", "--install", RELEASE]:
        raise AssertionError(f"unexpected deploy command {command!r}")
    return command[4:]


def render(chart_arguments):
    """Replay recipe arguments through `helm template`, which contacts no cluster."""
    chart, *flags = chart_arguments
    if (ROOT / chart).resolve() != CHART:
        raise AssertionError(f"deploy recipe targets {chart!r}, expected {CHART_ARGUMENT}")
    replay = ["helm", "template", RELEASE, chart]
    flags = iter(flags)
    for flag in flags:
        if flag == "--wait":  # only `helm upgrade` waits; rendered manifests are unaffected
            continue
        if flag not in VALUE_FLAGS + BARE_FLAGS:
            raise AssertionError(f"deploy recipe argument {flag!r} is not known to affect manifests")
        replay.append(flag)
        if flag in VALUE_FLAGS:
            replay.append(next(flags, ""))
    rendered = subprocess.run(replay, cwd=ROOT, text=True, capture_output=True)
    if rendered.returncode != 0:
        raise AssertionError(f"{' '.join(replay)} exited {rendered.returncode}: {rendered.stderr.strip()}")
    return [doc for doc in yaml.safe_load_all(rendered.stdout) if doc]


def image_tag(image):
    """Tag of an image reference, or None when it has none (host:5000/x is not a tag)."""
    repository, separator, tag = image.rpartition(":")
    return tag if separator and "/" not in tag else None


def pod_spec(docs, deployment_suffix):
    """Pod spec of the rendered `<RELEASE>-<deployment_suffix>` Deployment."""
    deployment, = [doc for doc in docs if doc["kind"] == "Deployment"
                   and doc["metadata"]["name"] == f"{RELEASE}-{deployment_suffix}"]
    return deployment["spec"]["template"]["spec"]


def pod_section(pod_spec, section):
    """Containers listed in a pod `section`; YAML null schedules none there."""
    value = pod_spec.get(section)
    if value is None:
        return []
    if not isinstance(value, list):
        raise AssertionError(f"pod spec {section!r} must be a list of containers, rendered {type(value).__name__}")
    return value


def container_in_section(pod_spec, name, section):
    """The one `name` container in the pod, which must run in `section`.

    A migration running beside the gateway as a regular container would
    otherwise pass every tag and region check.
    """
    placements = [(where, container) for where in POD_SECTIONS
                  for container in pod_section(pod_spec, where) if container["name"] == name]
    found_in = [where for where, _ in placements]
    if found_in != [section]:
        raise AssertionError(f"{name!r} must run only in {section}; pod sections holding it: {found_in}")
    return placements[0][1]


def container_env(container):
    entries = container.get("env")
    if entries is None:
        entries = []
    if not isinstance(entries, list):
        raise AssertionError(f"container {container['name']!r} env must be a list, rendered {type(entries).__name__}")
    return {entry["name"]: entry.get("value") for entry in entries}


def deploy_selection(docs):
    """Rendered field -> value for every tag, region and home-region fact, None if omitted."""
    by_name = {(doc["kind"], doc["metadata"]["name"]): doc for doc in docs}
    selection = {}
    for container_name, (section, deployment_suffix, env_keys) in SELECTED_CONTAINERS.items():
        container = container_in_section(pod_spec(docs, deployment_suffix), container_name, section)
        env = container_env(container)
        selection[f"{container_name}.image"] = image_tag(container["image"])
        selection.update({f"{container_name}.{key}": env.get(key) for key in env_keys})
    gateway = by_name["Deployment", f"{RELEASE}-gateway"]
    label_holders = {"Service": by_name["Service", f"{RELEASE}-gateway"], "Deployment": gateway,
                     "pod template": gateway["spec"]["template"]}
    for owner, doc in label_holders.items():
        selection[f"{owner} region label"] = doc["metadata"].get("labels", {}).get("region")
    gateway_config = yaml.safe_load(by_name["ConfigMap", f"{RELEASE}-config"]["data"]["config.yaml"])["gateway"]
    selection.update({f"config.yaml gateway.{key}": gateway_config.get(key) for key in ("region", "home_region")})
    return selection


def mismatched_fields(docs, region, home, version):
    """field -> (rendered, expected) for every field that does not carry its request value."""
    request = {"region": region, "home": home, "version": version}
    selection = deploy_selection(docs)
    return {field: (selection.get(field), request[source])
            for field, source in FIELD_SOURCE.items() if selection.get(field) != request[source]}


def with_container_moved(docs, name, target):
    """Copy of rendered docs with the `name` container moved to another pod section."""
    section, deployment_suffix, _ = SELECTED_CONTAINERS[name]
    mutant = copy.deepcopy(docs)
    pod = pod_spec(mutant, deployment_suffix)
    container, = [c for c in pod[section] if c["name"] == name]
    pod[section].remove(container)
    pod[target] = pod_section(pod, target) + [container]
    return mutant


def with_container_duplicated(docs, name, target):
    """Copy of rendered docs with the `name` container listed in `target` as well."""
    section, deployment_suffix, _ = SELECTED_CONTAINERS[name]
    mutant = copy.deepcopy(docs)
    pod = pod_spec(mutant, deployment_suffix)
    container, = [c for c in pod[section] if c["name"] == name]
    pod[target] = pod_section(pod, target) + [container]
    return mutant


class HelmDeployRegionContractTests(unittest.TestCase):
    def assert_selected(self, chart_arguments, region, version):
        mismatch = mismatched_fields(render(chart_arguments), region, HOME_REGIONS[region], version)
        self.assertEqual(mismatch, {}, "\n".join(
            f"{field}: rendered {observed!r}, expected {expected!r}" for field, (observed, expected) in mismatch.items()))

    def test_deploy_recipe_renders_each_shipped_region_and_tag(self):
        regions = shipped_regions()
        self.assertEqual(regions, sorted(HOME_REGIONS), "chart overlays and the oracle disagree on shipped regions")
        for region in regions:
            with self.subTest(region=region):
                self.assert_selected(deploy_helm_arguments(region, TAGS[region]), region, TAGS[region])

    def test_deploy_defaults_stay_sg_latest(self):
        self.assert_selected(deploy_helm_arguments(None, None), "sg", "latest")

    def test_non_deploy_help_does_not_expand_region(self):
        dry = subprocess.run(
            ["make", "-n", "help", "REGION=$(error non-deploy REGION was expanded)"],
            cwd=ROOT, text=True, capture_output=True,
        )
        self.assertEqual(dry.returncode, 0, dry.stderr)
        self.assertIn("usage: make <target>", dry.stdout)

    def test_deploy_tag_is_literal(self):
        self.assert_selected(deploy_helm_arguments("sg", NULL_TAG), "sg", NULL_TAG)

    def test_shipped_overlays_render_their_own_region(self):
        for region in shipped_regions():
            with self.subTest(region=region):
                self.assert_selected([CHART_ARGUMENT, "-f", f"{CHART_ARGUMENT}values-{region}.yaml"], region, "latest")

    def assert_region_rejected(self, region, dry):
        self.assertNotEqual(dry.returncode, 0, f"REGION={region!r} was accepted")
        self.assertIn(f"unknown REGION '{region}'", dry.stderr)
        listed = re.search(r"shipped regions: ([a-z ]+)\.", dry.stderr)
        self.assertIsNotNone(listed, f"error does not list the shipped regions: {dry.stderr.strip()}")
        self.assertEqual(sorted(listed.group(1).split()), shipped_regions())
        self.assertFalse([line for line in dry.stdout.splitlines() if line.startswith("helm ")],
                         "a helm command was printed for a REGION outside the allowlist")

    def test_unknown_region_stops_before_helm(self):
        for region in ("mars", "EU", "SG", "", "%"):
            with self.subTest(region=region):
                self.assert_region_rejected(region, make_deploy_dry_run([f"REGION={region}"]))

    def test_crafted_region_stops_before_helm(self):
        for region in CRAFTED_REGIONS:
            with self.subTest(region=region):
                self.assert_region_rejected(region, make_deploy_dry_run([f"REGION={region}"]))

    def test_region_make_expression_is_rejected_literally(self):
        region = "$(subst x,,x)sg"
        self.assert_region_rejected(region, make_deploy_dry_run([f"REGION={region}"]))

    def test_home_region_override_does_not_bypass_region_check(self):
        self.assert_region_rejected("mars", make_deploy_dry_run(["REGION=mars", "HOME_REGION=SG"]))

    def test_valid_region_uses_shipped_home_region_despite_cli_override(self):
        dry = make_deploy_dry_run(["REGION=eu", "HOME_REGION=SG"])
        self.assertEqual(dry.returncode, 0, dry.stderr)
        helm_lines = [line for line in dry.stdout.replace("\\\n", " ").splitlines() if line.startswith("helm ")]
        self.assertEqual(len(helm_lines), 1)
        command = shlex.split(helm_lines[0])
        self.assertIn("gateway.home_region=DE", command)
        self.assertNotIn("gateway.home_region=SG", command)

    def test_region_with_leading_space_in_environment_is_rejected(self):
        self.assert_region_rejected(" sg", make_deploy_dry_run([], env={**os.environ, "REGION": " sg"}))

    def test_unknown_region_in_environment_stops_before_helm(self):
        self.assert_region_rejected("mars", make_deploy_dry_run([], env={**os.environ, "REGION": "mars"}))

    def test_cli_leading_whitespace_uses_gnu_make_normalized_value(self):
        # GNU Make removes leading CLI assignment whitespace before this Makefile can inspect it.
        dry = make_deploy_dry_run(["REGION= sg"])
        self.assertEqual(dry.returncode, 0, dry.stderr)
        helm_lines = [line for line in dry.stdout.replace("\\\n", " ").splitlines() if line.startswith("helm ")]
        self.assertEqual(len(helm_lines), 1)
        command = shlex.split(helm_lines[0])
        self.assertIn("gateway.region=sg", command)
        self.assertIn("gateway.home_region=SG", command)

    def mismatched_field_names(self, chart_arguments, region, version):
        return set(mismatched_fields(render(chart_arguments), region, HOME_REGIONS[region], version))

    def test_negative_control_pre_fix_recipe_fails_tags_and_regions(self):
        version = TAGS["eu"]
        arguments = [argument.format(version=version) for argument in PRE_FIX_RECIPE_ARGUMENTS]
        self.assertEqual(self.mismatched_field_names(arguments, "eu", version), IMAGE_FIELDS | REGION_FIELDS)

    def test_negative_control_tag_without_region_fails_region_fields(self):
        version = TAGS["eu"]
        arguments = [CHART_ARGUMENT, "--set-string", f"image.tag={version}", "--namespace", "yabanin",
                     "--create-namespace", "--wait"]
        self.assertEqual(self.mismatched_field_names(arguments, "eu", version), REGION_FIELDS)

    def clean_deploy_render(self):
        """Rendered `make deploy REGION=sg` and its tag, asserted clean: the premise of each placement control."""
        version = TAGS["sg"]
        docs = render(deploy_helm_arguments("sg", version))
        self.assertEqual(mismatched_fields(copy.deepcopy(docs), "sg", "SG", version), {},
                         "control premise: the unmodified render must be clean")
        return docs, version

    def assert_placement_fails(self, docs, version, name, found_in):
        """The contract rejects `name`, naming exactly the pod sections `found_in`."""
        section = SELECTED_CONTAINERS[name][0]
        with self.assertRaises(AssertionError) as raised:
            mismatched_fields(docs, "sg", "SG", version)
        self.assertEqual(str(raised.exception),
                         f"{name!r} must run only in {section}; pod sections holding it: {found_in}")

    def test_negative_control_misplaced_container_fails_on_placement(self):
        docs, version = self.clean_deploy_render()
        for name, (section, _, _) in SELECTED_CONTAINERS.items():
            with self.subTest(container=name):
                target, = [where for where in POD_SECTIONS if where != section]
                self.assert_placement_fails(with_container_moved(docs, name, target), version, name, [target])

    def test_negative_control_duplicated_container_fails_on_placement(self):
        docs, version = self.clean_deploy_render()
        for name, (section, _, _) in SELECTED_CONTAINERS.items():
            for target in POD_SECTIONS:
                with self.subTest(container=name, also_in=target):
                    # both placements, in the order container_in_section scans the sections
                    self.assert_placement_fails(with_container_duplicated(docs, name, target), version, name,
                                                sorted([section, target], key=POD_SECTIONS.index))

    def test_null_pod_section_schedules_nothing(self):
        docs, version = self.clean_deploy_render()
        for deployment_suffix in ("admin", "mcp"):  # pods that schedule no init container
            with self.subTest(null=f"{deployment_suffix}.initContainers"):
                mutant = copy.deepcopy(docs)
                pod_spec(mutant, deployment_suffix)["initContainers"] = None
                self.assertEqual(mismatched_fields(mutant, "sg", "SG", version), {},
                                 "a null section with no expected container must stay clean")
        for name, (section, deployment_suffix, _) in SELECTED_CONTAINERS.items():
            with self.subTest(null=f"{deployment_suffix}.{section}"):
                mutant = copy.deepcopy(docs)
                pod_spec(mutant, deployment_suffix)[section] = None
                self.assert_placement_fails(mutant, version, name, [])

    def test_malformed_pod_section_fails_naming_its_type(self):
        docs, version = self.clean_deploy_render()
        for section in POD_SECTIONS:
            for rendered in ({"name": "migrate"}, "migrate", 0):
                with self.subTest(section=section, rendered=rendered):
                    mutant = copy.deepcopy(docs)
                    pod_spec(mutant, "gateway")[section] = rendered
                    with self.assertRaises(AssertionError) as raised:
                        mismatched_fields(mutant, "sg", "SG", version)
                    self.assertEqual(str(raised.exception), f"pod spec {section!r} must be a list of containers, "
                                                            f"rendered {type(rendered).__name__}")

    def test_null_container_env_leaves_required_region_unset(self):
        docs, version = self.clean_deploy_render()
        migrate = container_in_section(pod_spec(docs, "gateway"), "migrate", "initContainers")
        migrate["env"] = None
        self.assertEqual(mismatched_fields(docs, "sg", "SG", version), {"migrate.YABANIN_REGION": (None, "sg")})

    def test_non_list_container_env_fails_naming_its_type(self):
        docs, version = self.clean_deploy_render()
        migrate = container_in_section(pod_spec(docs, "gateway"), "migrate", "initContainers")
        for rendered in ({}, "bad", 0, False):
            with self.subTest(rendered=rendered):
                migrate["env"] = rendered
                with self.assertRaises(AssertionError) as raised:
                    mismatched_fields(docs, "sg", "SG", version)
                self.assertEqual(str(raised.exception),
                                 f"container 'migrate' env must be a list, rendered {type(rendered).__name__}")


if __name__ == "__main__":
    unittest.main()
