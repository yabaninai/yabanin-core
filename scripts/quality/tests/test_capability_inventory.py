import copy
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


REPO = Path(__file__).resolve().parents[3]
SCRIPT = Path("scripts/capability_inventory.py")
HANDLERS = "services/admin/handlers"

ALPHA = '''package handlers

const basePath = "/api/widgets"

func (h *AdminHandlers) mountAlpha(r chi.Router) {
\tr.Get("/api/widgets", h.listWidgets())
\tr.Post("/api/widgets", h.createWidget())
\tr.Get("/api/added", h.addedWidget())
\tr.Delete(basePath+"/{id}", h.deleteWidget)
\tr.Put("/api/widgets/{id}",
\t\th.updateWidget)
\t// r.Get("/api/commented", h.commentedOut())
}
'''

NESTED = '''package handlers

func mountNested(r chi.Router) {
\tr.Route("/api/orgs/{id}", func(sub chi.Router) {
\t\tsub.Get("/members", h.listMembers())
\t\tsub.Patch("/members/{memberId}", h.updateMember())
\t})
\tr.Mount("/auth", authR)
\tauthR.Get("/login", h.login())
\tauthR.Post("/logout", h.logout())
\tr.With(h.rootOnly()).Method(http.MethodPost, "/api/root/grants", h.grant())
\t/* r.Delete("/api/removed", h.removed()) */
\tr.Handle("/healthz", h.health())
}
'''

LOOKUP = '''package handlers

func (h *AdminHandlers) lookup(w http.ResponseWriter, r *http.Request) {
\torgID := r.Header.Get(OrgHeader)
\tpage := r.URL.Query().Get("page")
\titem, err := h.widgets.Get(r.Context(), orgID)
\tlast, err := h.widgets.Delete(r.Context(), orgID)
\t_ = item; _ = last; _ = err
}
'''

OPENAPI = '''openapi: "3.0.3"
info:
  title: Fixture
  version: "1.0.0"
paths:
  # widgets
  /api/widgets:
    get:
      operationId: listWidgets
    post:
      operationId: createWidget
  /api/widgets/{id}:
    put:
      operationId: updateWidget
    delete:
      operationId: deleteWidget
components:
  schemas:
    Error:
      type: object
'''


def record(number, method, path, state="verified"):
    return {"capability_id": f"cap-{number}", "method": method, "path": path, "state": state}


CAPABILITIES = [
    record(1, "GET", "/api/widgets"),
    record(2, "POST", "/api/widgets"),
    record(3, "DELETE", "/api/widgets/{id}"),
    record(4, "PUT", "/api/widgets/{id}"),
    record(5, "GET", "/api/orgs/{id}/members", "partial"),
    record(6, "PATCH", "/api/orgs/{id}/members/{memberId}", "partial"),
    record(7, "GET", "/auth/login", "protocol_only"),
    record(8, "POST", "/auth/logout", "protocol_only"),
    record(9, "POST", "/api/root/grants"),
    record(10, "GET", "/healthz", "protocol_only"),
    record(11, "GET", "/v1/feedback", "unavailable"),
]
REBINDS = [{"added": [record(12, "GET", "/api/added")]}]

SITES = [
    {"file": "alpha.go", "line": 6, "method": "GET", "path": "/api/widgets"},
    {"file": "alpha.go", "line": 7, "method": "POST", "path": "/api/widgets"},
    {"file": "alpha.go", "line": 8, "method": "GET", "path": "/api/added"},
    {"file": "alpha.go", "line": 9, "method": "DELETE", "path": "/api/widgets/{id}"},
    {"file": "alpha.go", "line": 10, "method": "PUT", "path": "/api/widgets/{id}"},
    {"file": "nested.go", "line": 5, "method": "GET", "path": "/api/orgs/{id}/members"},
    {"file": "nested.go", "line": 6, "method": "PATCH", "path": "/api/orgs/{id}/members/{memberId}"},
    {"file": "nested.go", "line": 9, "method": "GET", "path": "/auth/login"},
    {"file": "nested.go", "line": 10, "method": "POST", "path": "/auth/logout"},
    {"file": "nested.go", "line": 11, "method": "POST", "path": "/api/root/grants"},
    {"file": "nested.go", "line": 13, "method": "GET", "path": "/healthz"},
]
UNDOCUMENTED = [
    ["GET", "/api/added"],
    ["GET", "/api/orgs/{id}/members"],
    ["GET", "/auth/login"],
    ["GET", "/healthz"],
    ["PATCH", "/api/orgs/{id}/members/{memberId}"],
    ["POST", "/api/root/grants"],
    ["POST", "/auth/logout"],
]
UNRESOLVED_REGISTRATION = "registration method or path cannot be resolved"


class CapabilityInventoryTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "repo"
        self.sources = {"alpha.go": ALPHA, "nested.go": NESTED, "lookup.go": LOOKUP, "spec": OPENAPI}
        self.inventory = {"capabilities": list(CAPABILITIES), "rebinds": copy.deepcopy(REBINDS)}

    def write(self, relative, content):
        path = self.root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")

    def substitute(self, key, old, new):
        self.assertEqual(1, self.sources[key].count(old), f"the fixture no longer contains {old!r}")
        self.sources[key] = self.sources[key].replace(old, new)

    def run_tool(self, *arguments):
        for key, text in self.sources.items():
            self.write(f"{HANDLERS}/{key}" if key.endswith(".go") else "docs/api/admin.openapi.yaml", text)
        self.write("docs/ui-capability-matrix.json", json.dumps(self.inventory))
        return subprocess.run(
            [sys.executable, "-B", SCRIPT, "--root", str(self.root), *arguments], cwd=REPO,
            capture_output=True, encoding="utf-8", timeout=10,
        )

    def control(self, expected_exit, **expected):
        result = self.run_tool("--check")
        self.assertEqual(result.returncode, expected_exit, result.stdout + result.stderr)
        report = json.loads(result.stdout)
        for field, value in expected.items():
            self.assertEqual(report[field], value, field)
        return report

    def sites(self):
        return json.loads(self.run_tool("--sites").stdout)["sites"]

    def test_counts_match_the_hand_counted_fixture(self):
        result = self.run_tool()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertEqual(json.loads(result.stdout), {
            "route_registration_sites": 11,
            "unique_method_path_pairs": 11,
            "methods": {"DELETE": 1, "GET": 5, "PATCH": 1, "POST": 3, "PUT": 1},
            "openapi_operations": 4,
            "openapi_paths": 2,
            "registered_absent_from_inventory": [],
            "inventory_absent_from_source": [],
            "registered_not_in_openapi": UNDOCUMENTED,
            "openapi_not_registered": [],
            "inventory_records": 12,
            "unresolved": [],
        })

    def test_sites_name_each_registration_and_its_line(self):
        self.assertEqual(self.sites(), SITES)

    def test_check_passes_when_the_inventory_matches_the_source(self):
        self.control(0)

    def test_deleted_registration_is_reported_against_the_inventory(self):
        self.substitute("alpha.go", '\tr.Get("/api/widgets", h.listWidgets())\n', "")
        self.control(1, route_registration_sites=10, unique_method_path_pairs=10,
                     inventory_absent_from_source=[["GET", "/api/widgets"]],
                     registered_absent_from_inventory=[])

    def test_inventory_record_without_a_registration_is_reported(self):
        self.inventory["capabilities"].append(record(13, "GET", "/api/removed"))
        self.control(1, inventory_records=13, inventory_absent_from_source=[["GET", "/api/removed"]])

    def test_registration_without_an_inventory_record_is_reported(self):
        self.inventory["rebinds"] = []
        self.control(1, inventory_records=11, registered_absent_from_inventory=[["GET", "/api/added"]])

    def test_renamed_openapi_path_is_reported_in_both_directions(self):
        self.substitute("spec", "  /api/widgets/{id}:\n", "  /api/gadgets/{id}:\n")
        report = self.control(1, openapi_paths=2, openapi_not_registered=[
            ["DELETE", "/api/gadgets/{id}"], ["PUT", "/api/gadgets/{id}"]])
        self.assertEqual(len(report["registered_not_in_openapi"]), 9)
        self.assertIn(["PUT", "/api/widgets/{id}"], report["registered_not_in_openapi"])

    def test_computed_path_is_reported_instead_of_dropped(self):
        self.substitute("alpha.go", '\tr.Get("/api/added", h.addedWidget())\n',
                        '\tr.Get("/api/added", h.addedWidget())\n\tr.Get(computedPath, h.computed())\n')
        self.control(1, route_registration_sites=11,
                     unresolved=[{"file": "alpha.go", "line": 9, "reason": UNRESOLVED_REGISTRATION}])

    def test_const_declared_with_two_values_resolves_only_where_declared(self):
        self.sources["first.go"] = 'package handlers\n\nconst sharedPath = "/api/one"\n'
        self.sources["second.go"] = 'package handlers\n\nconst sharedPath = "/api/two"\n'
        self.sources["third.go"] = 'func mountThird(r chi.Router) {\n\tr.Get(sharedPath, h.third())\n}\n'
        self.control(1, unresolved=[{"file": "third.go", "line": 2, "reason": UNRESOLVED_REGISTRATION}])

    def test_file_local_const_wins_over_a_const_of_another_file(self):
        self.sources["beta.go"] = ('package handlers\n\nconst basePath = "/api/other"\n\n'
                                   'func mountBeta(r chi.Router) {\n\tr.Get(basePath, h.other())\n}\n')
        self.inventory["rebinds"][0]["added"].append(record(13, "GET", "/api/other"))
        self.control(0, route_registration_sites=12, inventory_records=13)
        self.assertEqual([site["path"] for site in self.sites() if site["file"] == "beta.go"], ["/api/other"])

    def test_route_group_prefix_that_is_not_a_const_is_reported(self):
        self.substitute("nested.go", 'r.Route("/api/orgs/{id}", func(sub chi.Router) {',
                        "r.Route(envPrefix, func(sub chi.Router) {")
        report = self.control(1)
        self.assertIn({"file": "nested.go", "line": 4, "reason": "route group prefix cannot be resolved"},
                      report["unresolved"])

    def test_router_name_mounted_at_two_paths_is_reported(self):
        self.substitute("nested.go", '\tr.Mount("/auth", authR)\n',
                        '\tr.Mount("/auth", authR)\n\tr.Mount("/other", authR)\n')
        report = self.control(1)
        self.assertIn({"file": "nested.go", "line": 9, "reason": "router name authR is mounted at two paths"},
                      report["unresolved"])

    def test_method_constant_that_is_not_known_is_reported(self):
        self.substitute("nested.go", "http.MethodPost", "verb")
        self.control(1, unresolved=[{"file": "nested.go", "line": 11, "reason": UNRESOLVED_REGISTRATION}])

    def test_openapi_path_key_without_a_slash_refuses_the_document(self):
        self.substitute("spec", "  /api/widgets:\n", "  api/widgets:\n")
        result = self.run_tool("--check")
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("unexpected path key in admin.openapi.yaml: 'api/widgets:'", result.stderr)
        self.assertEqual(result.stdout, "")

    def test_openapi_document_without_paths_refuses_the_document(self):
        self.substitute("spec", "paths:\n", "routes:\n")
        result = self.run_tool()
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("exactly one top-level `paths:` key", result.stderr)

    def test_tree_without_handlers_refuses_the_inputs(self):
        result = subprocess.run(
            [sys.executable, "-B", SCRIPT, "--root", str(self.root)], cwd=REPO,
            capture_output=True, encoding="utf-8", timeout=10,
        )
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("no handler files under", result.stderr)


if __name__ == "__main__":
    unittest.main()
