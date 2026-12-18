package handlers

// A transport-helper call whose URL is computed cannot be inventoried from
// its argument. It passes TestComputedURLCallsArePinned only when exactly one
// reviewed pin names the documented operation it addresses.
//
// The gate finds calls by matching helper names in the text; it does not
// parse TypeScript. Limits that remain: text the scan mistakes for an
// unterminated comment (markers inside a regular-expression literal) ends
// the scan of that file; obj.helper(…) and an aliased helper count by name;
// and a pin holds for the call expression, not for what its helper functions
// return.

import (
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// computedURLHelpers are the transport helpers whose URL argument reaches the
// admin API. fetch is left out: its targets are built at runtime and
// inventoried in the packet artifact.
var computedURLHelpers = []string{"fetchJSON", "readJSON", "postJSON", "sendMutation"}

// initMethodLiteral and initMethodKey read the method property of an init
// object literal at its top level; only the single-quoted value is read.
var (
	initMethodLiteral = regexp.MustCompile(`^method\s*:\s*'([A-Z]+)'$`)
	initMethodKey     = regexp.MustCompile(`^(method|"method"|` + "`method`" + `)\s*:`)
)

// uiComputedURLPins names the documented operation that each reviewed
// computed-URL call addresses. The key is helper, HTTP method and URL
// expression with runs of whitespace collapsed.
var uiComputedURLPins = map[string]uiAction{
	"fetchJSON GET policyDecisionsUrl(orgId, page, pageSize, filters, 'decisions')": {Method: "GET", Path: "/api/organizations/{}/policy-decisions"},
	"fetchJSON GET policyDecisionsUrl(orgId, page, pageSize, filters, 'requests')":  {Method: "GET", Path: "/api/organizations/{}/policy-decisions"},
	"fetchJSON GET route(org)": {Method: "GET", Path: "/api/orgs/{}/verified-chat-models"},
	"postJSON POST route(org)": {Method: "POST", Path: "/api/orgs/{}/verified-chat-models"},
	"postJSON DELETE path":     {Method: "DELETE", Path: "/api/orgs/{}/verified-chat-models/{}"},
}

// findComputedURLCalls returns the transport-helper calls that the literal
// inventory leaves out: a URL argument that is not one string literal, or an
// argument list that does not parse.
func findComputedURLCalls(src string) []callSite {
	var out []callSite
	for _, site := range findHelperCalls(src, computedURLHelpers) {
		if site.unparsed || !site.literal {
			out = append(out, site)
		}
	}
	return out
}

// computedCallWhy states why the literal inventory left the call out.
func computedCallWhy(site callSite) string {
	if site.unparsed || site.argsOpen {
		return "argument list the extractor cannot parse for " + site.helper
	}
	return "computed URL for " + site.helper + ": " + truncate(site.urlLiteral)
}

// scanFileComputedURLs reports each call that one file leaves out, at the
// line of its helper name.
func scanFileComputedURLs(rel, src string) []uiDynamicCall {
	var out []uiDynamicCall
	for _, site := range findComputedURLCalls(src) {
		out = append(out, uiDynamicCall{
			File: fmt.Sprintf("%s:%d", rel, 1+strings.Count(src[:site.argStart], "\n")),
			Why:  computedCallWhy(site),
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

// computedURLCallsInTree collects the calls of the dashboard source files
// that the inventory scans, sorted by call site. The selection is by file
// name, not by what the build ships.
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
// URL expression with runs of whitespace collapsed, so that a line shift does
// not stale a pin; a line break inserted inside a token does. ok is false
// when the method cannot be established: such a call cannot be pinned.
func computedURLPinKey(site callSite) (string, bool) {
	method, ok := computedSiteMethod(site)
	if !ok {
		return "", false
	}
	return strings.Join([]string{site.helper, method, strings.Join(strings.Fields(site.urlLiteral), " ")}, " "), true
}

// computedSiteMethod returns the HTTP verb of a computed call as its literal
// arguments and the default of its helper state it: postJSON without a
// method argument is POST, the others are GET. ok is false when the verb
// cannot be established, which includes a call whose argument list was cut
// short: its method argument may lie past the cut.
func computedSiteMethod(site callSite) (string, bool) {
	if site.unparsed || site.argsOpen {
		return "", false
	}
	switch site.helper {
	case "postJSON":
		args := splitTopLevelArgs(site.restArgs)
		if len(args) < 2 || strings.TrimSpace(args[1]) == "" {
			return "POST", true
		}
		return exactVerb(strings.TrimSpace(args[1]))
	case "sendMutation":
		return initMethod(site.restArgs)
	}
	return "GET", true
}

// exactVerb returns the verb when arg is one quoted method literal and
// nothing else. A conditional or concatenated expression can send another
// verb, so its text does not establish one.
func exactVerb(arg string) (string, bool) {
	verb, ok := unquotedVerb(arg)
	if !ok || strings.TrimSpace(arg[len(verb)+2:]) != "" {
		return "", false
	}
	return verb, true
}

// initMethod returns the verb that the init object of a sendMutation call
// states: the single-quoted method property of an object literal, or GET
// when there is none. ok is false when the method is stated any other way or
// the init is not an object literal: a shorthand, a spread, a quoted or
// computed key and a variable can carry any verb at runtime.
func initMethod(restArgs string) (string, bool) {
	init := strings.TrimSpace(splitTopLevelArgs(restArgs)[0])
	switch {
	case init == "":
		return "GET", true
	case !strings.HasPrefix(init, "{") || !strings.HasSuffix(init, "}"):
		return "", false
	}
	method := "GET"
	for _, prop := range splitTopLevelArgs(init[1 : len(init)-1]) {
		verb, stated, readable := initPropertyMethod(prop)
		if !readable {
			return "", false
		}
		if stated {
			method = verb
		}
	}
	return method, true
}

// initPropertyMethod reads one property of an init object literal. stated is
// true for a single-quoted method property; ok is false for any other
// property that could state the method.
func initPropertyMethod(prop string) (verb string, stated, ok bool) {
	prop = strings.TrimSpace(prop)
	switch {
	case strings.HasPrefix(prop, "..."), strings.HasPrefix(prop, "["):
		return "", false, false
	case initMethodLiteral.MatchString(prop):
		return initMethodLiteral.FindStringSubmatch(prop)[1], true, true
	case initMethodKey.MatchString(prop), prop == "method":
		return "", false, false
	}
	return "", false, true
}

// pinKeyMethod returns the HTTP method field of a pin key. The URL expression
// is the third field and may itself contain spaces.
func pinKeyMethod(key string) (string, bool) {
	_, rest, ok := strings.Cut(key, " ")
	if !ok {
		return "", false
	}
	method, _, ok := strings.Cut(rest, " ")
	return method, ok
}

// describeComputedCall states why a call was left out and the key a pin for
// it would need.
func describeComputedCall(d uiDynamicCall) string {
	if key, ok := computedURLPinKey(d.site); ok {
		return fmt.Sprintf("%s; pin key %q", d.Why, key)
	}
	return d.Why + "; HTTP method not established"
}

// resolveComputedURLPins splits the calls into the actions of the pinned ones
// and the calls that stay unpinned. stale names each pin that covered no call
// or more than one.
func resolveComputedURLPins(calls []uiDynamicCall) (pinned []uiAction, unpinned []uiDynamicCall, stale []string) {
	covered := make(map[string]int, len(uiComputedURLPins))
	for _, d := range calls {
		key, ok := computedURLPinKey(d.site)
		action, known := uiComputedURLPins[key]
		if !ok || !known {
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

// TestComputedURLCallsArePinned closes the inventory for the calls the
// extractor cannot read from a literal argument. A pinned operation must be
// documented: the pin is the only statement of what such a call addresses.
func TestComputedURLCallsArePinned(t *testing.T) {
	pinned, unpinned, stale := resolveComputedURLPins(computedURLCallsInTree(t))
	for _, d := range unpinned {
		advice := "pass a string literal, or pin the call in uiComputedURLPins with the documented operation it addresses"
		if _, established := computedURLPinKey(d.site); !established {
			advice = "write the URL and the HTTP method in a form the extractor reads before pinning the call"
		}
		t.Errorf("dashboard call the literal inventory leaves out (%s): %s — %s", d.File, describeComputedCall(d), advice)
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
	t.Logf("calls the literal inventory leaves out: %d pinned, %d unpinned; stale pins: %d", len(pinned), len(unpinned), len(stale))
}

func TestComputedURLPinsAgreeWithTheirKeys(t *testing.T) {
	for key, action := range uiComputedURLPins {
		if method, ok := pinKeyMethod(key); !ok || method != action.Method {
			t.Errorf("computed URL pin %q names %s: the key and the operation must agree on the method", key, action.Method)
		}
	}
}

// computedURLFixture holds the shapes of the shipped computed calls next to
// the neighbors that must not count and the other shapes the scan must read.
// Its line numbers count the element with the embedded newline as two lines.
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
	"// Wrapper function",
	"postJSON(phantom(org), {}, 'POST', undefined)",
	"const arrow = fetchJSON<() => string>(phantom(org))",
	"const spaced = fetchJSON <T>(phantom(org))",
	"const noted = postJSON /* mutation */ (phantom(org), {}, 'POST')",
	"export function* postJSON<T>(url: string) { yield url }",
	"const anonymous = function (): string { return '' }",
	"postJSON(phantom(org), {}, 'POST', undefined)",
	"const text = `${await fetchJSON(phantom(org))}${readJSON('/api/orgs/zz-hole-literal')}`",
	"void obj.function",
	"fetchJSON('/api/me')",
	"fetchJSON(phantom(org))",
	"postJSON(route(org), {}, 'POST' === method ? 'DELETE' : 'PUT')",
	"postJSON(route(org), {} /* ) */, 'DELETE')",
	"fetchJSON<'<'>(phantom(org))",
	"fetchJSON\r(\nphantom(org))",
	"fetchJSON?.(phantom(org))",
	"const broken = postJSON(phantom(org) /* ( */, {}, 'POST')",
}, "\n")

func fixtureLine(src string, offset int) int {
	return 1 + strings.Count(src[:offset], "\n")
}

func TestFindComputedURLCalls(t *testing.T) {
	var got, literal []string
	for _, site := range findComputedURLCalls(computedURLFixture) {
		expression := "<unparsed>"
		if !site.unparsed {
			expression = strings.Join(strings.Fields(site.urlLiteral), " ")
		}
		got = append(got, fmt.Sprintf("%d %s %s", fixtureLine(computedURLFixture, site.argStart), site.helper, expression))
	}
	const want = "5 fetchJSON url|9 fetchJSON route(org)|13 postJSON path" +
		"|17 postJSON phantom(org)|18 fetchJSON phantom(org)|19 fetchJSON phantom(org)" +
		"|20 postJSON phantom(org)|23 postJSON phantom(org)|24 fetchJSON phantom(org)" +
		"|27 fetchJSON phantom(org)|28 postJSON route(org)|29 postJSON route(org)" +
		"|30 fetchJSON phantom(org)|31 fetchJSON phantom(org)|33 fetchJSON phantom(org)" +
		"|34 postJSON <unparsed>"
	if got := strings.Join(got, "|"); got != want {
		t.Fatalf("calls left out by the literal inventory (line helper expression):\n got %s\nwant %s", got, want)
	}
	for _, site := range findCallSites(computedURLFixture, append([]string{"fetch"}, computedURLHelpers...)) {
		literal = append(literal, fmt.Sprintf("%d %s %s", fixtureLine(computedURLFixture, site.argStart), site.helper, site.urlLiteral))
	}
	const wantLiteral = "14 postJSON /api/orgs/${org}/zz-literal-probe|24 readJSON /api/orgs/zz-hole-literal|26 fetchJSON /api/me"
	if got := strings.Join(literal, "|"); got != wantLiteral {
		t.Errorf("literal sites (line helper URL):\n got %s\nwant %s", got, wantLiteral)
	}
}

func TestSkipDeclaration(t *testing.T) {
	declarations := []string{"function fetchJSON(", "export default function *fetchJSON(", "function\n  fetchJSON("}
	for _, src := range declarations {
		next, ok := skipDeclaration(src, strings.Index(src, "function"))
		if !ok || next != strings.Index(src, "(") {
			t.Errorf("skipDeclaration(%q) = (%d, %v); want the declared name skipped", src, next, ok)
		}
	}
	for _, src := range []string{"void obj.function", "obj?.function"} {
		if next, ok := skipDeclaration(src, strings.Index(src, "function")); ok {
			t.Errorf("skipDeclaration(%q) = (%d, %v); want a property name, not a declaration", src, next, ok)
		}
	}
}

func TestScanFileComputedURLsKeysEachCall(t *testing.T) {
	var got []string
	for _, d := range scanFileComputedURLs("api/fixture.ts", computedURLFixture) {
		key, ok := computedURLPinKey(d.site)
		if !ok {
			key = "-"
		}
		got = append(got, d.File+" "+key)
	}
	want := []string{
		"api/fixture.ts:5 fetchJSON GET url",
		"api/fixture.ts:9 fetchJSON GET route(org)",
		"api/fixture.ts:13 postJSON DELETE path",
		"api/fixture.ts:17 postJSON POST phantom(org)",
		"api/fixture.ts:18 fetchJSON GET phantom(org)",
		"api/fixture.ts:19 fetchJSON GET phantom(org)",
		"api/fixture.ts:20 postJSON POST phantom(org)",
		"api/fixture.ts:23 postJSON POST phantom(org)",
		"api/fixture.ts:24 fetchJSON GET phantom(org)",
		"api/fixture.ts:27 fetchJSON GET phantom(org)",
		"api/fixture.ts:28 -",
		"api/fixture.ts:29 -",
		"api/fixture.ts:30 fetchJSON GET phantom(org)",
		"api/fixture.ts:31 fetchJSON GET phantom(org)",
		"api/fixture.ts:33 fetchJSON GET phantom(org)",
		"api/fixture.ts:34 -",
	}
	if got, want := strings.Join(got, "\n"), strings.Join(want, "\n"); got != want {
		t.Fatalf("reported calls (site, pin key):\n got %s\nwant %s", got, want)
	}
}

func TestComputedSiteMethod(t *testing.T) {
	cases := []struct {
		name string
		site callSite
		verb string
		ok   bool
	}{
		{"fetchJSON is GET", callSite{helper: "fetchJSON"}, "GET", true},
		{"sendMutation without an init object is GET", callSite{helper: "sendMutation"}, "GET", true},
		{"sendMutation without a method property is GET", callSite{helper: "sendMutation", restArgs: " { body }"}, "GET", true},
		{"sendMutation with a nested method property is GET", callSite{helper: "sendMutation", restArgs: "{ headers: { method: 'PUT' } }"}, "GET", true},
		{"sendMutation with a single-quoted method", callSite{helper: "sendMutation", restArgs: "{ method: 'PUT', body }"}, "PUT", true},
		{"sendMutation with a shorthand method is unknown", callSite{helper: "sendMutation", restArgs: "{ method }"}, "", false},
		{"sendMutation with an identifier method value is unknown", callSite{helper: "sendMutation", restArgs: "{ method: verb }"}, "", false},
		{"sendMutation with an identifier init is unknown", callSite{helper: "sendMutation", restArgs: "init"}, "", false},
		{"sendMutation with a spread is unknown", callSite{helper: "sendMutation", restArgs: "{ body, ...init }"}, "", false},
		{"sendMutation with a double-quoted method is unknown", callSite{helper: "sendMutation", restArgs: `{ "method": "DELETE", body }`}, "", false},
		{"sendMutation with a computed key is unknown", callSite{helper: "sendMutation", restArgs: "{ [key]: 'DELETE' }"}, "", false},
		{"postJSON without a method argument is POST", callSite{helper: "postJSON", restArgs: "body"}, "POST", true},
		{"postJSON with an empty verb is unknown", callSite{helper: "postJSON", restArgs: "body, ''"}, "", false},
		{"postJSON with a verb argument", callSite{helper: "postJSON", restArgs: "{}, 'DELETE', opts"}, "DELETE", true},
		{"postJSON with an identifier method is unknown", callSite{helper: "postJSON", restArgs: "body, method"}, "", false},
		{"postJSON with a conditional verb is unknown", callSite{helper: "postJSON", restArgs: "body, 'POST' === method ? 'DELETE' : 'PUT'"}, "", false},
		{"postJSON with a concatenated verb is unknown", callSite{helper: "postJSON", restArgs: "body, 'PO' + 'ST'"}, "", false},
		{"postJSON with a verb followed by text is unknown", callSite{helper: "postJSON", restArgs: "body, 'POST' /* keep */ || 'PUT'"}, "", false},
		{"a call whose argument list was cut inside a comment is unknown", callSite{helper: "postJSON", urlLiteral: "route(org)", restArgs: "{} /* ", argsOpen: true}, "", false},
		{"an unparsed call is unknown", callSite{helper: "postJSON", unparsed: true}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if verb, ok := computedSiteMethod(tc.site); verb != tc.verb || ok != tc.ok {
				t.Errorf("computedSiteMethod = (%q, %v), want (%q, %v)", verb, ok, tc.verb, tc.ok)
			}
		})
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
		return uiDynamicCall{File: file, Why: computedCallWhy(site), site: site}
	}
	list := call("api/verifiedChat.ts:27", callSite{helper: "fetchJSON", urlLiteral: "route(org)"})
	add := call("api/verifiedChat.ts:31", callSite{helper: "postJSON", urlLiteral: "route(org)", restArgs: "body, 'POST', opts"})
	del := call("api/verifiedChat.ts:36", callSite{helper: "postJSON", urlLiteral: "path", restArgs: "{}, 'DELETE', opts"})
	decisions := call("api/policyDecisions.ts:118", callSite{helper: "fetchJSON", urlLiteral: "policyDecisionsUrl(orgId, page, pageSize, filters, 'decisions')"})
	requests := call("api/policyDecisions.ts:135", callSite{helper: "fetchJSON", urlLiteral: "policyDecisionsUrl(orgId, page, pageSize, filters, 'requests')"})
	probe := call("api/zzProbe.ts:4", callSite{helper: "postJSON", urlLiteral: "phantom(org)", restArgs: "{}, 'POST', opts"})
	unknownVerb := call("api/y.ts:5", callSite{helper: "postJSON", urlLiteral: "route(org)", restArgs: "body, method"})
	unparsed := call("api/w.ts:8", callSite{helper: "postJSON", unparsed: true})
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
			name:  "calls whose verb cannot be established stay reported",
			calls: []uiDynamicCall{list, add, del, decisions, requests, unknownVerb, unparsed},
			result: allPinned + "|api/y.ts:5 computed URL for postJSON: route(org);" +
				"api/w.ts:8 argument list the extractor cannot parse for postJSON|",
		},
		{
			name:  "a pinned call that appears twice is stale",
			calls: []uiDynamicCall{list, add, del, decisions, requests, second},
			result: allPinned + ";GET /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:40" +
				"||fetchJSON GET route(org) (2 calls)",
		},
		{
			name:  "a pin without its call is stale",
			calls: []uiDynamicCall{list, add, decisions, requests},
			result: "GET /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:27;" +
				"POST /api/orgs/{}/verified-chat-models <- api/verifiedChat.ts:31;" +
				"GET /api/organizations/{}/policy-decisions <- api/policyDecisions.ts:118;" +
				"GET /api/organizations/{}/policy-decisions <- api/policyDecisions.ts:135" +
				"||postJSON DELETE path (0 calls)",
		},
		{
			name:   "a report from the literal inventory stays reported and leaves every pin stale",
			calls:  []uiDynamicCall{{File: "api/x.ts:9", Why: "non-literal or unparseable URL for readJSON: `${a}${b}`"}},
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
