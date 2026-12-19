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
\tr.Post("/api/widgets", h.createWidgets())
\tr.Get("/api/added", h.addedWidget())
\tr.Delete(basePath+"/{id}", h.deleteWidget)
\tr.Put("/api/widgets/{id}",
\t\th.updateWidget)
\tr.With(h.readOnly()).Get("/api/widgets/{id}", h.widget())
\tconst detail = "/api/widget-detail"
\tr.Get(detail, h.widgetDetail())
\t// r.Get("/api/commented", h.commentedOut())
}
'''

GUARD = '''package handlers

func (h *AdminHandlers) mountGuard(r chi.Router) {
\tconst path = "/api/const-path"
\tr.Get(path, h.byConst())
\tr.With(h.bearer()).Method(http.MethodGet, "/api/plain", h.plain())
\tr.With(h.metricsBearerGuard, httpmw.MethodGuard(http.MethodGet, http.MethodHead)).Handle("/metrics", h.metrics())
}
'''

LOOKUP = """package handlers

func (h *AdminHandlers) lookup(w http.ResponseWriter, r *http.Request) {
	orgID := r.Header.Get(OrgHeader)
	page := r.URL.Query().Get("page")
	item, err := h.widgets.Get(r.Context(), orgID)
	last, err := h.widgets.Delete(r.Context(), orgID)
	note := `r.Get("/api/in-a-string", h.notARoute())`
	_ = item; _ = last; _ = err; _ = page; _ = orgID; _ = note
}
"""

NESTED = '''package handlers

func (h *AdminHandlers) mountNested(r chi.Router) {
\tr.Route("/api/orgs/{id}", func(sub chi.Router) {
\t\tsub.Get("/members", h.listMembers())
\t\tsub.Patch("/members/{memberId}", h.updateMember())
\t\tsub.Route("/keys", func(keys chi.Router) {
\t\t\tkeys.Get("/", h.listKeys())
\t\t})
\t})
\tauthR := chi.NewRouter()
\t/*
\t r.Get("/api/in-comment", h.notARoute())
\t*/
\tauthR.Get("/login", h.login())
\tauthR.Post("/logout", h.logout())
\tr.Mount("/auth", authR)
\troot := chi.NewRouter()
\troot.Get("/healthz", h.health())
\tr.Mount("/", root)
\tr.With(h.rootOnly()).Method(http.MethodPost, "/api/root/grants", h.grant())
\tr.With(h.readGuard()).Method(http.MethodHead, "/api/head", h.head())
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
      operationId: createWidgets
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
    record(5, "GET", "/api/widgets/{id}"),
    record(6, "GET", "/api/widget-detail"),
    record(7, "GET", "/api/const-path"),
    record(8, "GET", "/api/plain"),
    record(9, "GET", "/metrics", "protocol_only"),
    record(10, "GET", "/api/orgs/{id}/members", "partial"),
    record(11, "PATCH", "/api/orgs/{id}/members/{memberId}", "partial"),
    record(12, "GET", "/api/orgs/{id}/keys/", "partial"),
    record(13, "GET", "/auth/login", "protocol_only"),
    record(14, "POST", "/auth/logout", "protocol_only"),
    record(15, "GET", "/healthz", "protocol_only"),
    record(16, "POST", "/api/root/grants"),
    record(17, "HEAD", "/api/head", "partial"),
    record(18, "GET", "/v1/feedback", "unavailable"),
]
REBINDS = [{"added": [record(19, "GET", "/api/added")]}]

SITES = [
    {"file": "alpha.go", "line": 6, "method": "GET", "path": "/api/widgets"},
    {"file": "alpha.go", "line": 7, "method": "POST", "path": "/api/widgets"},
    {"file": "alpha.go", "line": 8, "method": "GET", "path": "/api/added"},
    {"file": "alpha.go", "line": 9, "method": "DELETE", "path": "/api/widgets/{id}"},
    {"file": "alpha.go", "line": 10, "method": "PUT", "path": "/api/widgets/{id}"},
    {"file": "alpha.go", "line": 12, "method": "GET", "path": "/api/widgets/{id}"},
    {"file": "alpha.go", "line": 14, "method": "GET", "path": "/api/widget-detail"},
    {"file": "guard.go", "line": 5, "method": "GET", "path": "/api/const-path"},
    {"file": "guard.go", "line": 6, "method": "GET", "path": "/api/plain"},
    {"file": "guard.go", "line": 7, "method": "GET", "path": "/metrics"},
    {"file": "nested.go", "line": 5, "method": "GET", "path": "/api/orgs/{id}/members"},
    {"file": "nested.go", "line": 6, "method": "PATCH", "path": "/api/orgs/{id}/members/{memberId}"},
    {"file": "nested.go", "line": 8, "method": "GET", "path": "/api/orgs/{id}/keys/"},
    {"file": "nested.go", "line": 15, "method": "GET", "path": "/auth/login"},
    {"file": "nested.go", "line": 16, "method": "POST", "path": "/auth/logout"},
    {"file": "nested.go", "line": 19, "method": "GET", "path": "/healthz"},
    {"file": "nested.go", "line": 21, "method": "POST", "path": "/api/root/grants"},
    {"file": "nested.go", "line": 22, "method": "HEAD", "path": "/api/head"},
]
UNDOCUMENTED = [
    ["GET", "/api/added"],
    ["GET", "/api/const-path"],
    ["GET", "/api/orgs/{id}/keys/"],
    ["GET", "/api/orgs/{id}/members"],
    ["GET", "/api/plain"],
    ["GET", "/api/widget-detail"],
    ["GET", "/api/widgets/{id}"],
    ["GET", "/auth/login"],
    ["GET", "/healthz"],
    ["GET", "/metrics"],
    ["HEAD", "/api/head"],
    ["PATCH", "/api/orgs/{id}/members/{memberId}"],
    ["POST", "/api/root/grants"],
    ["POST", "/auth/logout"],
]
PATH_UNRESOLVED = "registration path cannot be resolved"


class CapabilityInventoryTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name) / "repo"
        self.sources = {"alpha.go": ALPHA, "guard.go": GUARD, "lookup.go": LOOKUP,
                        "nested.go": NESTED, "spec": OPENAPI}
        self.inventory = {"capabilities": copy.deepcopy(CAPABILITIES), "rebinds": copy.deepcopy(REBINDS)}

    def write(self, relative, content):
        path = self.root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")

    def substitute(self, key, old, new):
        self.assertEqual(1, self.sources[key].count(old), f"the fixture no longer contains {old!r}")
        self.sources[key] = self.sources[key].replace(old, new)

    def run_tool(self, *arguments):
        for key, text in self.sources.items():
            relative = f"{HANDLERS}/{key}" if key.endswith(".go") else "docs/api/admin.openapi.yaml"
            self.write(relative, text)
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

    def refuses(self, *fragments):
        result = self.run_tool()
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertEqual(result.stdout, "")
        for fragment in fragments:
            self.assertIn(fragment, result.stderr)

    def test_counts_match_the_hand_counted_fixture(self):
        result = self.run_tool()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertEqual(json.loads(result.stdout), {
            "route_registration_sites": 18,
            "unique_method_path_pairs": 18,
            "methods": {"DELETE": 1, "GET": 11, "HEAD": 1, "PATCH": 1, "POST": 3, "PUT": 1},
            "openapi_operations": 4,
            "openapi_paths": 2,
            "registered_absent_from_inventory": [],
            "inventory_absent_from_source": [],
            "registered_not_in_openapi": UNDOCUMENTED,
            "guard_pack_routes_not_in_openapi": [],
            "openapi_not_registered": [],
            "inventory_records": 19,
            "unresolved": [],
        })

    def test_sites_name_each_registration_and_its_line(self):
        self.assertEqual(self.sites(), SITES)

    def test_check_passes_when_the_inventory_matches_the_source(self):
        self.control(0)

    def test_deleted_registration_is_reported_against_the_inventory(self):
        self.substitute("alpha.go", '\tr.Get("/api/widgets", h.listWidgets())\n', "")
        self.control(1, route_registration_sites=17, unique_method_path_pairs=17,
                     inventory_absent_from_source=[["GET", "/api/widgets"]],
                     registered_absent_from_inventory=[])

    def add_guard_pack_comparison(self):
        path = "/api/guard-packs/compare-sample"
        self.sources["guard-packs.go"] = (
            "package handlers\n"
            f'const guardCompareSampleRoute = "{path}"\n'
            "func (h *AdminHandlers) mountGuardPacks(r chi.Router) {\n"
            "\tr.Post(guardCompareSampleRoute, h.guardPacks.handleCompareSample)\n}\n"
        )
        self.substitute("spec", "components:\n",
                        f"  {path}:\n    post:\n      operationId: compareGuardPackSample\ncomponents:\n")
        self.inventory["capabilities"].append(record(20, "POST", path))
        return ["POST", path]

    def test_guard_pack_comparison_without_registration_fails_check(self):
        pair = self.add_guard_pack_comparison()
        self.control(0)
        self.substitute("guard-packs.go", "\tr.Post(guardCompareSampleRoute, h.guardPacks.handleCompareSample)\n", "")
        self.control(1, inventory_absent_from_source=[pair], openapi_not_registered=[pair])

    def test_invented_guard_pack_operation_fails_check(self):
        self.add_guard_pack_comparison()
        self.substitute("spec", "      operationId: compareGuardPackSample\n",
                        "      operationId: compareGuardPackSample\n    get:\n      operationId: inventedComparison\n")
        self.control(1, inventory_absent_from_source=[],
                     openapi_not_registered=[["GET", "/api/guard-packs/compare-sample"]])

    def test_guard_pack_registration_without_openapi_fails_check(self):
        pair = self.add_guard_pack_comparison()
        self.substitute("spec", f"  {pair[1]}:\n    post:\n      operationId: compareGuardPackSample\n", "")
        self.control(1, registered_absent_from_inventory=[], guard_pack_routes_not_in_openapi=[pair])

    def test_duplicated_registration_with_one_record_is_reported(self):
        line = '\tr.Get("/api/widgets", h.listWidgets())\n'
        self.substitute("alpha.go", line, line + '\tr.Get("/api/widgets", h.listWidgetsAgain())\n')
        self.control(1, route_registration_sites=19, unique_method_path_pairs=18,
                     registered_absent_from_inventory=[["GET", "/api/widgets"]])

    def test_two_records_for_one_registration_are_reported(self):
        self.inventory["capabilities"].append(record(20, "POST", "/api/widgets"))
        self.control(1, inventory_records=20, inventory_absent_from_source=[["POST", "/api/widgets"]])

    def test_inventory_record_without_a_registration_is_reported(self):
        self.inventory["capabilities"].append(record(20, "GET", "/api/removed"))
        self.control(1, inventory_records=20, inventory_absent_from_source=[["GET", "/api/removed"]])

    def test_registration_without_an_inventory_record_is_reported(self):
        self.inventory["rebinds"] = []
        self.control(1, inventory_records=18, registered_absent_from_inventory=[["GET", "/api/added"]])

    def test_renamed_openapi_path_is_reported_in_both_directions(self):
        self.substitute("spec", "  /api/widgets/{id}:\n", "  /api/gadgets/{id}:\n")
        report = self.control(1, openapi_paths=2, openapi_not_registered=[
            ["DELETE", "/api/gadgets/{id}"], ["PUT", "/api/gadgets/{id}"]])
        self.assertEqual(len(report["registered_not_in_openapi"]), 16)
        self.assertIn(["PUT", "/api/widgets/{id}"], report["registered_not_in_openapi"])

    def test_stale_operation_after_a_column_zero_comment_is_reported(self):
        self.substitute("spec", "components:\n",
                        "# a comment at column zero\n  /api/stale:\n    get:\n      operationId: stale\n"
                        "components:\n")
        self.control(1, openapi_paths=3, openapi_not_registered=[["GET", "/api/stale"]])

    def test_operation_indented_deeper_than_its_siblings_is_reported(self):
        self.substitute("spec", "components:\n",
                        "  /api/deep:\n      get:\n          operationId: deep\ncomponents:\n")
        self.control(1, openapi_paths=3, openapi_not_registered=[["GET", "/api/deep"]])

    def test_scalar_operation_is_refused(self):
        self.substitute("spec", "    post:\n      operationId: createWidgets\n", "    post: 42\n")
        self.refuses("unexpected key under /api/widgets in admin.openapi.yaml: 'post: 42'")

    def test_operation_key_nested_under_an_operation_is_refused(self):
        self.substitute("spec", "      operationId: listWidgets\n",
                        "      operationId: listWidgets\n      post:\n        operationId: nested\n")
        self.refuses("nested key under /api/widgets in admin.openapi.yaml: 'post:'")

    def test_openapi_path_key_without_a_slash_is_refused(self):
        self.substitute("spec", "  /api/widgets:\n", "  api/widgets:\n")
        self.refuses("unexpected path key in admin.openapi.yaml: 'api/widgets:'")

    def test_openapi_document_without_paths_is_refused(self):
        self.substitute("spec", "paths:\n", "routes:\n")
        self.refuses("exactly one top-level `paths:` key")

    def test_inventory_fields_with_the_wrong_container_are_refused(self):
        self.inventory = {"capabilities": {}, "rebinds": []}
        self.refuses("inventory field 'capabilities' must be a JSON array")
        self.inventory = {"capabilities": [], "rebinds": ""}
        self.refuses("whose `rebinds` is an array of objects")
        self.inventory = {"capabilities": [{"method": "GET", "path": 7, "state": "verified"}]}
        self.refuses("an inventory record needs string method, path and state")

    def test_tree_without_handlers_is_refused(self):
        result = subprocess.run(
            [sys.executable, "-B", SCRIPT, "--root", str(self.root)], cwd=REPO,
            capture_output=True, encoding="utf-8", timeout=10,
        )
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("no handler files under", result.stderr)

    def test_function_without_its_closing_brace_is_refused(self):
        self.substitute("nested.go", "h.head())\n}\n", "h.head())\n")
        self.refuses("unbalanced braces")

    def test_computed_path_is_reported_instead_of_dropped(self):
        line = '\tr.Get("/api/added", h.addedWidget())\n'
        self.substitute("alpha.go", line, line + "\tr.Get(computedPath, h.computed())\n")
        self.control(1, route_registration_sites=18,
                     unresolved=[{"file": "alpha.go", "line": 9, "reason": PATH_UNRESOLVED}])

    def test_literal_with_an_escape_is_reported_instead_of_dropped(self):
        line = '\tr.Get("/api/added", h.addedWidget())\n'
        self.substitute("alpha.go", line, line + '\tr.Get("\\x2fescaped", h.escaped())\n')
        self.control(1, unresolved=[{"file": "alpha.go", "line": 9, "reason": PATH_UNRESOLVED}])

    def test_call_with_a_computed_pattern_on_a_router_is_reported(self):
        self.substitute("nested.go", "\tr.Mount(\"/auth\", authR)\n",
                        "\tr.Mount(\"/auth\", authR)\n\tr.Get(prefixOf(\"/api/head\"), h.byFunction())\n")
        self.control(1, unresolved=[{"file": "nested.go", "line": 18, "reason": PATH_UNRESOLVED}])

    def test_const_shadowed_in_a_nested_block_is_not_resolved(self):
        self.substitute("guard.go", "\tr.Get(path, h.byConst())\n",
                        "\t{ path := \"/api/shadowed\"; r.Get(path, h.byConst()) }\n")
        report = self.control(1, route_registration_sites=17,
                              unresolved=[{"file": "guard.go", "line": 5, "reason": PATH_UNRESOLVED}])
        self.assertEqual(report["inventory_absent_from_source"], [["GET", "/api/const-path"]])

    def test_function_local_const_does_not_reach_another_file(self):
        line = '\tr.Get("/api/added", h.addedWidget())\n'
        self.substitute("alpha.go", line, line + "\tr.Get(path, h.elsewhere())\n")
        self.control(1, unresolved=[{"file": "alpha.go", "line": 9, "reason": PATH_UNRESOLVED}])

    def test_package_const_shadowed_anywhere_is_not_resolved(self):
        self.substitute("nested.go", "\tauthR := chi.NewRouter()\n",
                        "\tauthR := chi.NewRouter()\n\tbasePath := \"/api/local\"\n\t_ = basePath\n")
        self.control(1, route_registration_sites=17,
                     unresolved=[{"file": "alpha.go", "line": 9, "reason": PATH_UNRESOLVED}])

    def test_pattern_shaped_call_on_something_not_declared_a_router_is_reported(self):
        self.substitute("lookup.go", "\t_ = item;", "\t_, _ = h.widgets.Get(\"/api/ghost\", out)\n\t_ = item;")
        self.control(1, unresolved=[{"file": "lookup.go", "line": 9,
                                     "reason": "receiver h is not declared as a router"}])

    def test_methodless_registration_without_the_guard_is_reported(self):
        line = "\tr.With(h.bearer()).Method(http.MethodGet, \"/api/plain\", h.plain())\n"
        self.substitute("guard.go", line, line + "\tr.Handle(\"/api/all\", h.all())\n")
        self.control(1, unresolved=[{"file": "guard.go", "line": 7,
                                     "reason": "Handle registration has no inventoried HTTP method"}])

    def test_verbs_outside_the_inventory_are_reported(self):
        self.substitute("nested.go", "\tr.Mount(\"/auth\", authR)\n",
                        "\tr.Mount(\"/auth\", authR)\n\tr.Head(\"/api/head-only\", h.headOnly())\n")
        self.control(1, unresolved=[{"file": "nested.go", "line": 18,
                                     "reason": "Head registration has no inventoried HTTP method"}])

    def test_unknown_method_constant_is_reported(self):
        self.substitute("guard.go", "http.MethodGet, \"/api/plain\"", "verb, \"/api/plain\"")
        self.control(1, unresolved=[{"file": "guard.go", "line": 6,
                                     "reason": "Method registration has no inventoried HTTP method"}])

    def test_route_group_prefix_that_is_not_a_const_is_reported(self):
        self.substitute("nested.go", 'r.Route("/api/orgs/{id}", func(sub chi.Router) {',
                        "r.Route(envPrefix, func(sub chi.Router) {")
        report = self.control(1)
        self.assertEqual([(entry["line"], entry["reason"]) for entry in report["unresolved"]],
                         [(5, "route group prefix cannot be resolved"),
                          (6, "route group prefix cannot be resolved"),
                          (8, "route group prefix cannot be resolved")])

    def test_router_name_mounted_at_two_paths_is_reported(self):
        self.substitute("nested.go", "\tr.Mount(\"/auth\", authR)\n",
                        "\tr.Mount(\"/auth\", authR)\n\tr.Mount(\"/other\", authR)\n")
        self.control(1, unresolved=[{"file": "nested.go", "line": 17,
                                     "reason": "router name authR is mounted at two paths"}])

    def test_raw_literal_path_on_an_undeclared_receiver_is_reported(self):
        self.substitute("lookup.go", "\t_ = item;", "\t_, _ = h.widgets.Get(`/api/raw`, out)\n\t_ = item;")
        self.control(1, unresolved=[{"file": "lookup.go", "line": 9,
                                     "reason": "receiver h is not declared as a router"}])

    def test_grouped_var_shadowing_a_const_is_not_resolved(self):
        self.substitute("guard.go", "\tr.Get(path, h.byConst())\n",
                        "\t{\n\t\tvar (\n\t\t\tpath = \"/api/grouped\"\n\t\t)\n\t\tr.Get(path, h.byConst())\n\t}\n")
        report = self.control(1)
        self.assertEqual([(entry["line"], entry["reason"]) for entry in report["unresolved"]],
                         [(9, PATH_UNRESOLVED)])

    def test_const_text_inside_a_raw_string_is_not_a_declaration(self):
        self.sources["note.go"] = ('package handlers\n\nfunc (h *AdminHandlers) mountNote(r chi.Router) {\n'
                                   '\tnote := `\nconst path = "/api/fake"\n`\n\tr.Get(path, h.fake())\n\t_ = note\n}\n')
        self.control(1, unresolved=[{"file": "note.go", "line": 7, "reason": PATH_UNRESOLVED}])

    def test_flow_style_path_item_is_refused(self):
        self.substitute("spec", "components:\n",
                        '  /api/flow: {get: {responses: {"200": {description: OK}}}}\ncomponents:\n')
        self.refuses("path item in flow style is not supported in admin.openapi.yaml: /api/flow")

    def test_operation_that_opens_a_scalar_is_refused(self):
        self.substitute("spec", "      operationId: listWidgets\n", "      42\n")
        self.refuses("operation GET /api/widgets does not open a mapping in admin.openapi.yaml")

    def test_comment_after_an_operation_key_is_accepted(self):
        self.substitute("spec", "    get:\n      operationId: listWidgets\n",
                        "    get: # comment\n      operationId: listWidgets\n")
        self.control(0, openapi_operations=4)

    def test_guard_that_admits_another_method_does_not_make_a_get(self):
        self.substitute("guard.go", "http.MethodGet, http.MethodHead", "http.MethodGet, http.MethodPost")
        self.control(1, unresolved=[{"file": "guard.go", "line": 7,
                                     "reason": "Handle registration has no inventoried HTTP method"}])

    def test_handle_func_is_reported(self):
        self.substitute("guard.go", "\tr.Get(path, h.byConst())\n",
                        "\tr.Get(path, h.byConst())\n\tr.HandleFunc(\"/api/func\", h.byFunc())\n")
        self.control(1, unresolved=[{"file": "guard.go", "line": 6,
                                     "reason": "HandleFunc registration has no inventoried HTTP method"}])

    def test_derived_router_keeps_the_prefix_of_its_group(self):
        self.sources["derived.go"] = ('package handlers\n\nfunc (h *AdminHandlers) mountDerived(r chi.Router) {\n'
                                      '\tr.Route("/api/derived", func(outer chi.Router) {\n'
                                      '\t\tinner := outer.With(h.readOnly())\n'
                                      '\t\tinner.Get("/inner", h.inner())\n\t})\n}\n')
        self.inventory["rebinds"][0]["added"].append(record(20, "GET", "/api/derived/inner"))
        self.control(0, route_registration_sites=19, inventory_records=20)

    def test_mount_of_a_router_mounted_later_keeps_both_prefixes(self):
        self.sources["order.go"] = ('package handlers\n\nfunc (h *AdminHandlers) mountOrder(r chi.Router) {\n'
                                    '\ta := chi.NewRouter()\n\ta.Mount("/b", b)\n\tb.Get("/child", h.child())\n'
                                    '\tr.Mount("/a", a)\n}\n')
        self.inventory["rebinds"][0]["added"].append(record(20, "GET", "/a/b/child"))
        self.control(0, route_registration_sites=19, inventory_records=20)

    def test_router_name_shadowed_in_a_block_is_reported(self):
        self.substitute("nested.go", "\tr.Mount(\"/auth\", authR)\n",
                        "\tr.Mount(\"/auth\", authR)\n\t{ var r kv; r.Get(\"/api/ghost\", h.ghost()) }\n")
        self.control(1, unresolved=[{"file": "nested.go", "line": 18,
                                     "reason": "receiver r is shadowed here"}])

    def test_one_line_function_at_the_end_of_a_file_is_read(self):
        self.sources["marker.go"] = "package handlers\n\nfunc marker() {}"
        self.control(0)

    def test_rebind_entry_that_is_not_an_object_is_refused(self):
        self.inventory["rebinds"] = [None]
        self.refuses("whose `rebinds` is an array of objects")


if __name__ == "__main__":
    unittest.main()
