package handlers

// The dashboard action extractor cannot read a computed URL. Every such call
// is reported, and only a reviewed pin naming a documented operation passes.

import (
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"testing"
)

// computedURLHelpers are the transport helpers whose URL argument reaches the
// admin API. fetch keeps its explicit exclusion in scanFileActions.
var computedURLHelpers = []string{"fetchJSON", "readJSON", "postJSON", "sendMutation"}

// uiComputedURLPins states the operation that each reviewed computed-URL
// call addresses, keyed by helper, HTTP method and URL expression. Each pin
// must cover exactly one call in the dashboard: a computed call without a
// pin fails TestComputedURLCallsArePinned, and so does a pin that covers no
// call or more than one.
var uiComputedURLPins = map[string]uiAction{
	"fetchJSON GET policyDecisionsUrl(orgId, page, pageSize, filters, 'decisions')": {Method: "GET", Path: "/api/organizations/{}/policy-decisions"},
	"fetchJSON GET policyDecisionsUrl(orgId, page, pageSize, filters, 'requests')":  {Method: "GET", Path: "/api/organizations/{}/policy-decisions"},
	"fetchJSON GET route(org)": {Method: "GET", Path: "/api/orgs/{}/verified-chat-models"},
	"postJSON POST route(org)": {Method: "POST", Path: "/api/orgs/{}/verified-chat-models"},
	"postJSON DELETE path":     {Method: "DELETE", Path: "/api/orgs/{}/verified-chat-models/{}"},
}

// findComputedURLCalls returns the calls of the transport helpers whose URL
// argument is not one string literal.
func findComputedURLCalls(src string) []callSite {
	var out []callSite
	for _, site := range findHelperCalls(src, computedURLHelpers) {
		if !site.literal && !helperDeclaredAt(src, site.argStart) {
			out = append(out, site)
		}
	}
	return out
}

// helperDeclaredAt reports whether the helper name at i is declared here
// (function fetchJSON<T>(url: string, …)) instead of called: a parameter
// list is not a URL argument.
func helperDeclaredAt(src string, i int) bool {
	j := i
	for j > 0 && isCallSpace(src[j-1]) {
		j--
	}
	if !strings.HasSuffix(src[:j], "function") {
		return false
	}
	return j == len("function") || !isIdentPart(src[j-len("function")-1])
}

// scanFileComputedURLs reports each computed-URL call of one file.
func scanFileComputedURLs(rel, src string) []uiDynamicCall {
	var out []uiDynamicCall
	for _, site := range findComputedURLCalls(src) {
		out = append(out, uiDynamicCall{
			File: fmt.Sprintf("%s:%d", rel, 1+strings.Count(src[:site.argStart], "\n")),
			Why:  "computed URL for " + site.helper + ": " + truncate(site.urlLiteral),
			site: site,
		})
	}
	return out
}

// isDashboardSource reports the shipped TypeScript files the inventory scans:
// test fixtures mock arbitrary paths.
func isDashboardSource(name string) bool {
	return (strings.HasSuffix(name, ".ts") || strings.HasSuffix(name, ".tsx")) && !strings.Contains(name, ".test.")
}

// computedURLCallsInTree collects the computed-URL calls of every shipped
// dashboard source file, sorted by call site.
func computedURLCallsInTree(tb testing.TB) []uiDynamicCall {
	tb.Helper()
	var out []uiDynamicCall
	fsys := os.DirFS(dashboardSrcRoot)
	err := fs.WalkDir(fsys, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		switch {
		case walkErr != nil:
			return walkErr
		case d.IsDir() || !isDashboardSource(d.Name()):
			return nil
		}
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			return err
		}
		out = append(out, scanFileComputedURLs(rel, string(raw))...)
		return nil
	})
	if err != nil {
		tb.Fatalf("walk %s: %v", dashboardSrcRoot, err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

// computedURLPinKey identifies a computed call by helper, HTTP method and
// URL expression, so that a line shift or a reformat does not stale a pin.
func computedURLPinKey(site callSite) string {
	return strings.Join([]string{site.helper, computedSiteMethod(site), strings.Join(strings.Fields(site.urlLiteral), " ")}, " ")
}

// computedSiteMethod returns the HTTP verb of a computed call as its literal
// arguments state it. The defaults are those of the helpers.
func computedSiteMethod(site callSite) string {
	switch site.helper {
	case "postJSON":
		if args := splitTopLevelArgs(site.restArgs); len(args) >= 2 {
			if m, ok := unquotedVerb(strings.TrimSpace(args[1])); ok {
				return m
			}
		}
	case "sendMutation":
		if args := splitTopLevelArgs(site.restArgs); len(args) >= 1 {
			if m := methodLiteral.FindStringSubmatch(args[0]); m != nil {
				return m[1]
			}
		}
	}
	return "GET"
}

// resolveComputedURLPins splits the computed calls into the actions of the
// pinned ones and the calls that stay unpinned. stale names each pin that
// covered no call or more than one.
func resolveComputedURLPins(calls []uiDynamicCall) (pinned []uiAction, unpinned []uiDynamicCall, stale []string) {
	covered := make(map[string]int, len(uiComputedURLPins))
	for _, d := range calls {
		key := computedURLPinKey(d.site)
		action, ok := uiComputedURLPins[key]
		if !ok {
			unpinned = append(unpinned, d)
			continue
		}
		covered[key]++
		pinned = append(pinned, uiAction{Method: action.Method, Path: action.Path, Files: []string{d.File}})
	}
	for key := range uiComputedURLPins {
		if covered[key] != 1 {
			stale = append(stale, fmt.Sprintf("%s (%d calls)", key, covered[key]))
		}
	}
	sort.Strings(stale)
	return pinned, unpinned, stale
}

// TestComputedURLCallsArePinned closes the inventory for calls whose URL the
// extractor cannot read. A pinned operation must be documented, because the
// pin is the only statement of what such a call addresses.
func TestComputedURLCallsArePinned(t *testing.T) {
	pinned, unpinned, stale := resolveComputedURLPins(computedURLCallsInTree(t))
	for _, d := range unpinned {
		t.Errorf("dashboard call through a computed URL (%s): %s — pass a string literal, or pin the call in uiComputedURLPins with the operation it addresses", d.File, d.Why)
	}
	for _, s := range stale {
		t.Errorf("computed URL pin %s: a pin must cover exactly one dashboard call", s)
	}
	adminSpec := parseOpenAPIRoutes(t, adminOpenAPISpec)
	gatewaySpec := gatewaySideOps(t, parseOpenAPIRoutes(t, gatewayOpenAPISpec))
	adminGolden := parseGoldenRoutes(t, adminRoutesGolden)
	gatewayGolden := parseGoldenRoutes(t, gatewayRoutesGolden)
	for _, a := range pinned {
		switch tier := classifyUIAction(a, adminSpec, gatewaySpec, adminGolden, gatewayGolden); tier {
		case "admin-spec", "gateway-spec":
		default:
			t.Errorf("pinned operation %s %s (%s) classifies as %q: a pin must name a documented operation", a.Method, a.Path, strings.Join(a.Files, ", "), tier)
		}
	}
	t.Logf("computed URL calls: %d, all pinned to documented operations", len(pinned))
}

// computedURLFixture mirrors the shapes of api/verifiedChat.ts next to three
// neighbors that must not count: a helper declaration, a comment and a string.
var computedURLFixture = strings.Join([]string{
	"import { fetchJSON, postJSON } from './http.ts'",
	"",
	"// postJSON(phantom(org), {}) inside a comment is not a call.",
	"export async function postJSON<T>(url: string, body: unknown): Promise<T> {",
	"  return fetchJSON<T>(url, body)",
	"}",
	"const note = 'postJSON(phantom(org), {})'",
	"export function list(org: string) {",
	"  return fetchJSON<{ data?: string[] }>(route(org), scoped(org))",
	"}",
	"export async function disable(org: string, row: Row) {",
	"  const path = `${route(org)}/${row.model_name}?revision=${row.key_version}`",
	"  await postJSON(path, {}, 'DELETE', scoped(org))",
	"  await postJSON(`/api/orgs/${org}/zz-literal-probe`, {}, 'POST')",
	"}",
}, "\n")

func TestFindComputedURLCalls(t *testing.T) {
	var got []string
	for _, site := range findComputedURLCalls(computedURLFixture) {
		line := 1 + strings.Count(computedURLFixture[:site.argStart], "\n")
		got = append(got, fmt.Sprintf("%d %s %s", line, site.helper, strings.Join(strings.Fields(site.urlLiteral), " ")))
	}
	const want = "5 fetchJSON url|9 fetchJSON route(org)|13 postJSON path"
	if got := strings.Join(got, "|"); got != want {
		t.Fatalf("computed calls (line helper expression):\n got %s\nwant %s", got, want)
	}
	literal := findCallSites(computedURLFixture, append([]string{"fetch"}, computedURLHelpers...))
	if len(literal) != 1 || literal[0].helper != "postJSON" || literal[0].urlLiteral != "/api/orgs/${org}/zz-literal-probe" {
		t.Errorf("literal sites = %+v; want only the zz-literal-probe template", literal)
	}
}

func TestScanFileComputedURLsKeysEachCall(t *testing.T) {
	var got []string
	for _, d := range scanFileComputedURLs("api/fixture.ts", computedURLFixture) {
		got = append(got, d.File+" "+computedURLPinKey(d.site))
	}
	want := []string{
		"api/fixture.ts:5 fetchJSON GET url",
		"api/fixture.ts:9 fetchJSON GET route(org)",
		"api/fixture.ts:13 postJSON DELETE path",
	}
	if got, want := strings.Join(got, "\n"), strings.Join(want, "\n"); got != want {
		t.Fatalf("reported computed calls (site, pin key):\n got %s\nwant %s", got, want)
	}
}

func TestIsDashboardSource(t *testing.T) {
	cases := map[string]bool{"a.ts": true, "a.tsx": true, "a.test.ts": false, "a.test.tsx": false, "a.js": false, "a.ts.bak": false}
	for name, want := range cases {
		if got := isDashboardSource(name); got != want {
			t.Errorf("isDashboardSource(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestResolveComputedURLPins(t *testing.T) {
	call := func(file string, site callSite) uiDynamicCall {
		return uiDynamicCall{File: file, Why: "computed URL for " + site.helper + ": " + site.urlLiteral, site: site}
	}
	list := call("api/verifiedChat.ts:27", callSite{helper: "fetchJSON", urlLiteral: "route(org)"})
	add := call("api/verifiedChat.ts:31", callSite{helper: "postJSON", urlLiteral: "route(org)", restArgs: "body, 'POST', opts"})
	del := call("api/verifiedChat.ts:36", callSite{helper: "postJSON", urlLiteral: "path", restArgs: "{}, 'DELETE', opts"})
	probe := call("api/zzProbe.ts:4", callSite{helper: "postJSON", urlLiteral: "phantom(org)", restArgs: "{}, 'POST', opts"})
	unparsed := uiDynamicCall{File: "api/x.ts:9", Why: "non-literal or unparseable URL for readJSON: `${a}${b}`"}
	decisions := call("api/policyDecisions.ts:118", callSite{helper: "fetchJSON", urlLiteral: "policyDecisionsUrl(orgId, page, pageSize, filters, 'decisions')"})
	requests := call("api/policyDecisions.ts:135", callSite{helper: "fetchJSON", urlLiteral: "policyDecisionsUrl(orgId, page, pageSize, filters, 'requests')"})
	second := list
	second.File = "api/verifiedChat.ts:40"
	const allPinned = "GET /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:27;" +
		"POST /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:31;" +
		"DELETE /api/orgs/{}/verified-chat-models/{} <- api/verifiedChat.ts:36;" +
		"GET /api/organizations/{}/policy-decisions <- api/policyDecisions.ts:118;" +
		"GET /api/organizations/{}/policy-decisions <- api/policyDecisions.ts:135"
	const noneStale = "fetchJSON GET policyDecisionsUrl(orgId, page, pageSize, filters, 'decisions') (0 calls);" +
		"fetchJSON GET policyDecisionsUrl(orgId, page, pageSize, filters, 'requests') (0 calls);" +
		"fetchJSON GET route(org) (0 calls);postJSON DELETE path (0 calls);postJSON POST route(org) (0 calls)"

	cases := []struct {
		name   string
		calls  []uiDynamicCall
		result string
	}{
		{
			name:   "the five shipped calls resolve to their operations",
			calls:  []uiDynamicCall{list, add, del, decisions, requests},
			result: allPinned + "||",
		},
		{
			name:   "an unreviewed computed call stays reported",
			calls:  []uiDynamicCall{list, probe, add, del, decisions, requests},
			result: allPinned + "|api/zzProbe.ts:4 computed URL for postJSON: phantom(org)|",
		},
		{
			name:   "a pinned call that appears twice is stale",
			calls:  []uiDynamicCall{list, add, del, decisions, requests, second},
			result: allPinned + ";GET /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:40||fetchJSON GET route(org) (2 calls)",
		},
		{
			name:  "a pin without its call is stale",
			calls: []uiDynamicCall{list, add, decisions, requests},
			result: "GET /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:27;POST /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:31;" +
				"GET /api/organizations/{}/policy-decisions <- api/policyDecisions.ts:118;GET /api/organizations/{}/policy-decisions <- api/policyDecisions.ts:135" +
				"||postJSON DELETE path (0 calls)",
		},
		{
			name:   "a literal the extractor cannot parse is never pinned",
			calls:  []uiDynamicCall{unparsed},
			result: "|api/x.ts:9 non-literal or unparseable URL for readJSON: `${a}${b}`|" + noneStale,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pinned, left, stale := resolveComputedURLPins(tc.calls)
			var parts, reported []string
			for _, a := range pinned {
				parts = append(parts, fmt.Sprintf("%s %s <- %s", a.Method, a.Path, strings.Join(a.Files, ",")))
			}
			for _, d := range left {
				reported = append(reported, d.File+" "+d.Why)
			}
			if got := strings.Join(parts, ";") + "|" + strings.Join(reported, ";") + "|" + strings.Join(stale, ";"); got != tc.result {
				t.Errorf("pinned|reported|stale:\n got %s\nwant %s", got, tc.result)
			}
		})
	}
}
