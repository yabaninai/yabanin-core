package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/cache"
	"github.com/reireirei/yabanin/pkg/config"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/retry"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// hello is five characters, which price to 12,500 micro-USD at the fixture rate.
const (
	packServiceChatBody     = `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	packServiceChatBound    = 12_500
	packServiceSecondOrg    = "423e4567-e89b-42d3-a456-426614174003"
	packServiceAuthRef      = "scan-credential"
	packServiceNoFindings   = `{"revision":"v1","findings":[]}`
	packServiceFinding      = `{"revision":"v1","findings":[{"field":"text","start":0,"end":5,"type":"marker"}]}`
	packServiceAuditFinding = `{"revision":"v1","findings":[{"field":"text","start":0,"end":5,"type":"audit-term"}]}`
)

type packServiceChat struct {
	gw       *gateway
	prices   *pricing.UnitFilePricer
	model    *rt02Upstream
	service  *packServiceFixture
	meter    *packServiceAdmissionFixture
	bindings []string
	events   []*eventpub.Event
}

// newPackServiceChat drives the real chat handler against an independent model
// sink and a local TLS service; both count every arrival. Paid hops are admitted
// by a fixture controller.
func newPackServiceChat(t *testing.T, reply http.HandlerFunc) *packServiceChat {
	t.Helper()
	c := newPackServiceChatBase(t, reply)
	c.meter = &packServiceAdmissionFixture{bound: packServiceChatBound}
	t.Cleanup(swapFor(&packServiceAdmissionFor, func(*gateway) packServiceAdmission { return c.meter }))
	return c
}

// newPackServiceChatBase leaves admission and the invocation store to its caller.
func newPackServiceChatBase(t *testing.T, reply http.HandlerFunc) *packServiceChat {
	t.Helper()
	c := &packServiceChat{model: newRT02Upstream(t), service: newPackServiceFixture(t, reply)}
	c.prices = packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	c.gw = streamTestGateway(c.model.srv.URL)
	c.gw.retryPolicy, c.gw.wl = retry.Policy{MaxAttempts: 1}, &rt02Access{}
	c.gw.unitPricer = c.prices
	t.Cleanup(swapFor(&packServiceTransportFor, func(config.PackServiceAllowedOrigins) *packServiceTransport { return c.service.transport(t, true) }))
	t.Cleanup(observeEvent(func(ev *eventpub.Event) { c.events = append(c.events, ev) }))
	return c
}

func swapFor[T any](slot *T, value T) func() {
	previous := *slot
	*slot = value
	return func() { *slot = previous }
}

// assign enables a verified service-check profile for the organization and adds its
// operator binding. The profile's own matcher declares the finding type a reply may carry.
func (c *packServiceChat) assign(t *testing.T, org, serviceID, findingType, effect, deadline string) {
	t.Helper()
	c.bind(org, serviceID, deadline)
	packID := serviceID + ".profile"
	raw := packServiceProgramDocument(packID, serviceID, findingType, effect, deadline)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, packID+".json"), []byte(raw), 0o600))
	pack, err := profile.LoadServiceProgram(dir, packID, "GLOBAL", fmt.Sprintf("%x", sha256.Sum256([]byte(raw))))
	require.NoError(t, err)
	if c.gw.verticalReg == nil {
		c.gw.verticalReg = verticals.NewRegistry()
	}
	require.NoError(t, c.gw.verticalReg.Register(pack))
	require.NoError(t, c.gw.verticalReg.EnableFor(org, packID))
}

// bind adds the operator binding for the organization's service check.
func (c *packServiceChat) bind(org, serviceID, deadline string) {
	price := `,"price":{"provider":"pack-service","model":"test-check","sha256":"` + c.prices.Provenance().SHA256 + `"}`
	c.bindings = append(c.bindings, packServiceBindingRow(org, serviceID, c.service.server.URL, deadline, price))
}

// packServiceBindingRow is one operator binding: a literal HTTPS origin and path
// plus the caps the fixture program declares; price is an optional member suffix.
func packServiceBindingRow(org, serviceID, origin, deadline, price string) string {
	return `{"org_id":"` + org + `","id":"` + serviceID + `","target":"fixture","revision":"v1","enabled":true,"method":"POST",
"origin":"` + origin + `","path":"/` + serviceID + `/v1","operation":"chat_input_text","purpose":"check","data_class":"sample","recipient_role":"processor",
"permitted_fields":["prompt"],"processing_location":"SG","storage_location":"SG","evidence_expires":"2030-01-01T00:00:00Z",
"input":{"id":"service.text-input.v1","sha256":"190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"},
"output":{"id":"service.findings.v1","sha256":"2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"},
"credential_ref":"` + packServiceAuthRef + `","deadline":"` + deadline + `","request_byte_cap":64,"reply_byte_cap":1024,"max_in_flight":2,"max_cost":100000` + price + `}`
}

// packServiceProgramDocument is a synthetic service program whose one check is
// declared for the service ID; it is pinned by both the vertical and pin paths.
func packServiceProgramDocument(packID, serviceID, findingType, effect, deadline string) string {
	return `{"schema_version":"vertical.profile.v1","pack_id":"` + packID + `","pack_version":"1","region":"GLOBAL","name":"Fixture","description":"Synthetic service check",
"defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["local"],"cross_border_allowed":false,"data_residency":"GLOBAL"},
"program":{"version":2,"requires":{"local_operators":{"min_major":1,"max_major":1}},"services":[
{"id":"` + serviceID + `","capability":"remote_evaluate","min_major":1,"max_major":1,
"input":{"id":"service.text-input.v1","sha256":"190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"},
"output":{"id":"service.findings.v1","sha256":"2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"},
"projection":{"field":"prompt","wire":"text","type":"string"},"channel":"chat_input_text","deadline":"` + deadline + `",
"request_byte_cap":64,"reply_byte_cap":1024,"max_in_flight":2,"max_cost":100000,"effect":"` + effect + `"}],
"matchers":{"terms":{"kind":"substring","source":"prompt","fold":"both","collect":"first_rule","terms":["alpha"],"type":"` + findingType + `","message":"found %q","code":1}},
"evaluate":{"reason":"empty","checks":[]},
"transform":{"metadata_init":"on_write","steps":[{"op":"service_check","service_id":"` + serviceID + `"}]},
"report":{"encoding":"json_v1","fields":[{"name":"count","kind":"number","value":0}]}}}`
}

// install points the startup variables at a fresh bindings file, the fixture's
// allow-listed origin and a valid credential, lets arrange replace one of them,
// then runs the production loader.
func (c *packServiceChat) install(t *testing.T, document string, arrange func(*testing.T)) error {
	t.Helper()
	name := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(name, []byte(document), 0o600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", c.service.server.URL)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, packServiceAuthRef), []byte("sample-token\n"), 0o600))
	t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", dir)
	if arrange != nil {
		arrange(t)
	}
	return loadPackServiceAssignments(&gatewayWiring{cfg: c.gw.cfg, l: c.gw.log}, c.gw)
}

func (c *packServiceChat) document(transform ...func(string) string) string {
	rows := strings.Join(c.bindings, ",")
	for _, f := range transform {
		rows = f(rows)
	}
	return `{"bindings":[` + rows + `]}`
}

func packServiceChatPost(t *testing.T, gw *gateway, org, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", org)
	rec := httptest.NewRecorder()
	gw.chatCompletions(rec, req)
	return rec
}

func requirePackServiceCode(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var got struct {
		Error struct{ Code, Message string }
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, code, got.Error.Code)
	require.NotContains(t, rec.Body.String(), "hello", "a refusal never echoes request content")
	require.Empty(t, rec.Header().Get(packServiceCoverageHeader))
}

func (c *packServiceChat) requireHop(t *testing.T, org string, outcome eventpub.PackServiceOutcome) {
	t.Helper()
	var hops []*eventpub.Event
	for _, ev := range c.events {
		if ev.Endpoint == "pack_service" {
			hops = append(hops, ev)
		}
	}
	require.Len(t, hops, 1, "one settled service hop")
	require.Equal(t, outcome, hops[0].PackService.Outcome)
	store := c.gw.invocations.(*fakeInvocationStore)
	var admitted []admissionRecord
	for _, rec := range store.admitted {
		if rec.ModelRequested == "test-check" {
			admitted = append(admitted, rec)
		}
	}
	require.Len(t, admitted, 1, "the hop is admitted once under the bound organization")
	require.Equal(t, org, admitted[0].OrgID)
	require.Equal(t, "chat", admitted[0].Kind)
}

// sealedHelloBody is the exact wire bytes of the sealed "hello" projection.
const sealedHelloBody = "{\"text\":\"hello\"}"

func TestPackServiceChatMandatoryOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, reply, deadline, code string
		status                      int
		model                       int
		receipt                     eventpub.PackServiceOutcome
	}{
		{"bad reply", `{"ok":1}`, "5s", "pack_service_invalid_reply", http.StatusServiceUnavailable, 0, eventpub.PackServiceDegraded},
		{"match", packServiceFinding, "5s", "pack_service_match", http.StatusForbidden, 0, eventpub.PackServiceCheckedMatch},
		{"timeout", "", "300ms", "pack_service_timeout", http.StatusServiceUnavailable, 0, eventpub.PackServiceDegraded},
		{"clean", packServiceNoFindings, "5s", "", http.StatusOK, 1, eventpub.PackServiceCheckedNoMatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPackServiceChat(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.reply == "" {
					<-r.Context().Done()
					return
				}
				packServiceTestReply(tc.reply)(w, r)
			})
			c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", tc.deadline)
			require.NoError(t, c.install(t, c.document(), nil))
			rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
			if tc.status == http.StatusOK {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), `"content":"ok"`)
				require.Equal(t, "clean", rec.Header().Get(packServiceCoverageHeader))
			} else {
				requirePackServiceCode(t, rec, tc.status, tc.code)
			}
			require.Equal(t, tc.model, c.model.totalCalls(), "model arrivals")
			require.EqualValues(t, 1, c.service.count.Load(), "exactly one service dispatch")
			arrival := receivePackServiceTest(t, c.service.requests)
			require.Equal(t, "POST /scan.check/v1", arrival.method+" "+arrival.path)
			require.Zero(t, bytes.Compare([]byte(arrival.body), []byte(sealedHelloBody)), "only the declared prompt is sealed into the request")
			require.Equal(t, []string{"Bearer sample-token"}, arrival.headers.Values("Authorization"))
			c.requireHop(t, packServiceTestOrg, tc.receipt)
		})
	}
}

func TestPackServiceChatAdvisoryReportsCoverage(t *testing.T) {
	for _, tc := range []struct{ name, reply, coverage string }{
		{"bad reply", `{"ok":1}`, "degraded"},
		{"match", packServiceFinding, "degraded"},
		{"clean", packServiceNoFindings, "clean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPackServiceChat(t, packServiceTestReply(tc.reply))
			c.assign(t, packServiceTestOrg, "scan.check", "marker", "advisory", "5s")
			require.NoError(t, c.install(t, c.document(), nil))
			rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.coverage, rec.Header().Get(packServiceCoverageHeader), "advisory reports coverage, never a verdict")
			require.Equal(t, 1, c.model.totalCalls())
			require.EqualValues(t, 1, c.service.count.Load())
		})
	}
}

func TestPackServiceChatUnassignedAndDisabledMakeNoCall(t *testing.T) {
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	require.NoError(t, c.install(t, c.document(), nil))

	rec := packServiceChatPost(t, c.gw, packServiceSecondOrg, packServiceChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, rec.Header().Get(packServiceCoverageHeader), "an unassigned organization is not checked")
	require.Equal(t, 1, c.model.totalCalls())
	require.Zero(t, c.service.count.Load(), "an unassigned organization never reaches the service")

	disabled := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	disabled.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	require.NoError(t, disabled.install(t, disabled.document(func(rows string) string {
		return strings.Replace(rows, `"enabled":true`, `"enabled":false`, 1)
	}), nil))
	rec = packServiceChatPost(t, disabled.gw, packServiceTestOrg, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusServiceUnavailable, "pack_service_unavailable")
	require.Equal(t, 0, disabled.model.totalCalls(), "a mandatory assignment without a usable binding blocks")
	require.Zero(t, disabled.service.count.Load(), "a disabled binding never reaches the service")
	require.Empty(t, disabled.events, "nothing was dispatched, so nothing is accounted")
}

func TestPackServiceChatSecondFixtureUsesSameOperator(t *testing.T) {
	c := newPackServiceChat(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audit.check/v1" {
			packServiceTestReply(packServiceAuditFinding)(w, r)
			return
		}
		packServiceTestReply(packServiceNoFindings)(w, r)
	})
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	c.assign(t, packServiceSecondOrg, "audit.check", "audit-term", "mandatory", "5s")
	require.NoError(t, c.install(t, c.document(), nil))
	require.Len(t, c.gw.packServices.assignments, 2)

	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = packServiceChatPost(t, c.gw, packServiceSecondOrg, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusForbidden, "pack_service_match")
	require.Equal(t, 1, c.model.totalCalls(), "only the clean fixture reaches the model")
	require.EqualValues(t, 2, c.service.count.Load())
	audit := receivePackServiceTest(t, c.service.requests)
	require.Equal(t, "/scan.check/v1", audit.path)
	audit = receivePackServiceTest(t, c.service.requests)
	require.Equal(t, "/audit.check/v1", audit.path)
	require.Zero(t, bytes.Compare([]byte(audit.body), []byte(sealedHelloBody)), "the audited body must be the sealed bytes")
}

func TestPackServiceChatMandatoryRefusesUnsupportedRequests(t *testing.T) {
	const tools = `{"model":"m","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`
	const stream = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	const media = `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"https://example.invalid/x.png"}}]}]}`
	for _, tc := range []struct {
		name, body string
		verified   bool
		status     int
	}{
		{"streaming", stream, false, http.StatusBadRequest},
		{"tools", tools, false, http.StatusBadRequest},
		{"media", media, false, http.StatusBadRequest},
		{"verified chat mode", packServiceChatBody, true, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
			c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
			require.NoError(t, c.install(t, c.document(), nil))
			c.gw.cfg.VerifiedChatOnly = tc.verified
			rec := packServiceChatPost(t, c.gw, packServiceTestOrg, tc.body)
			requirePackServiceCode(t, rec, tc.status, "pack_service_unsupported")
			require.Zero(t, c.service.count.Load())
			require.Equal(t, 0, c.model.totalCalls())
			require.Empty(t, c.events)
		})
	}
	t.Run("advisory proceeds unsupported", func(t *testing.T) {
		c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
		c.assign(t, packServiceTestOrg, "scan.check", "marker", "advisory", "5s")
		require.NoError(t, c.install(t, c.document(), nil))
		for _, body := range []string{tools, stream} {
			rec := packServiceChatPost(t, c.gw, packServiceTestOrg, body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, "unsupported", rec.Header().Get(packServiceCoverageHeader))
		}
		require.Zero(t, c.service.count.Load())
		require.Equal(t, 2, c.model.totalCalls())
	})
}

func TestPackServiceChatMandatoryBlocksBeforePrimedCache(t *testing.T) {
	c := newPackServiceChat(t, packServiceTestReply(`{"ok":1}`))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	require.NoError(t, c.install(t, c.document(), nil))
	primed := &rt02Cache{hit: &cache.CacheHit{Data: []byte(rt02CachedDoc), SourceType: "exact", Similarity: 1.0}}
	c.gw.cache = primed

	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusServiceUnavailable, "pack_service_invalid_reply")
	require.NotContains(t, rec.Body.String(), "from-cache")
	require.Zero(t, primed.lookups, "the check precedes the cache branch")
	require.Equal(t, 0, c.model.totalCalls())
	require.EqualValues(t, 1, c.service.count.Load())
}

func TestPackServiceChatWithoutStartupFileKeepsLocalRefusal(t *testing.T) {
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "compliance check failed")
	require.NotContains(t, rec.Body.String(), "pack_service")
	require.Equal(t, 0, c.model.totalCalls())
	require.Zero(t, c.service.count.Load())
}

func TestPackServiceLoadAssignmentsAllOrNothing(t *testing.T) {
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	valid := c.document()
	withoutCredentialDir := func(t *testing.T, directory string) {
		t.Helper()
		t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", directory)
	}
	for _, tc := range []struct {
		name     string
		document string
		arrange  func(*testing.T)
	}{
		{"malformed document", `{`, nil},
		{"unknown member", strings.Replace(valid, `"enabled":true`, `"enabled":true,"url":"x"`, 1), nil},
		{"binding without a profile", strings.Replace(valid, packServiceTestOrg, packServiceSecondOrg, 1), nil},
		{"binding above the declaration", strings.Replace(valid, `"request_byte_cap":64`, `"request_byte_cap":128`, 1), nil},
		{"credentials directory unset", valid, func(t *testing.T) { t.Helper(); withoutCredentialDir(t, "") }},
		{"credential missing", valid, func(t *testing.T) { t.Helper(); withoutCredentialDir(t, t.TempDir()) }},
		{"credential not a bearer token", valid, func(t *testing.T) { t.Helper(); packServiceWriteCredential(t, "not a token") }},
		{"credential is a symlink", valid, func(t *testing.T) {
			t.Helper()
			dir := t.TempDir()
			real := filepath.Join(dir, "real")
			require.NoError(t, os.WriteFile(real, []byte("sample-token"), 0o600))
			require.NoError(t, os.Symlink(real, filepath.Join(dir, packServiceAuthRef)))
			withoutCredentialDir(t, dir)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, c.install(t, tc.document, tc.arrange))
			require.Nil(t, c.gw.packServices, "a refused snapshot installs nothing")
		})
	}
	t.Run("several checks for one organization", func(t *testing.T) {
		other := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
		other.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
		other.assign(t, packServiceTestOrg, "audit.check", "audit-term", "advisory", "5s")
		require.ErrorContains(t, other.install(t, other.document(), nil), "several service checks")
		require.Nil(t, other.gw.packServices)
	})
	require.NoError(t, c.install(t, `{"bindings":[]}`, nil))
	require.Nil(t, c.gw.packServices, "no bindings, no runtime")
	require.NoError(t, c.install(t, valid, nil))
	installed := c.gw.packServices.assignments[packServiceTestOrg]
	require.Equal(t, "scan.check", installed.decl.ID)
	require.Equal(t, []string{"marker"}, installed.types)
	token, err := c.gw.packServices.credentials[packServiceAuthRef]()
	require.NoError(t, err)
	require.Equal(t, "sample-token", token)
	binding, err := c.gw.packServices.services.ResolveService(t.Context(), packServiceTestOrg, "scan.check")
	require.NoError(t, err)
	require.Equal(t, packServiceAuthRef, binding.CredentialRef)
}

func packServiceWriteCredential(t *testing.T, token string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, packServiceAuthRef), []byte(token), 0o600))
	t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", dir)
}

func TestPackServiceStartupWiringThroughBuildGateway(t *testing.T) {
	name := filepath.Join(t.TempDir(), "services.json")
	cfg := newGatewayConfig("header", "startup-test-key", "")
	build := func(t *testing.T) (*gateway, error) {
		t.Helper()
		return buildGateway(cfg, nil, nil, fuzzDiscardLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	}
	t.Run("no file", func(t *testing.T) {
		t.Setenv("YABANIN_PACK_SERVICES_FILE", "")
		gw, err := build(t)
		require.NoError(t, err)
		require.Nil(t, gw.packServices)
	})
	t.Run("empty bindings", func(t *testing.T) {
		require.NoError(t, os.WriteFile(name, []byte(`{"bindings":[]}`), 0o600))
		t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
		gw, err := build(t)
		require.NoError(t, err)
		require.Nil(t, gw.packServices)
	})
	t.Run("binding without a verified profile", func(t *testing.T) {
		c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
		c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
		// The production registry loads no program profile, so the same binding has no grant.
		require.NoError(t, os.WriteFile(name, []byte(c.document()), 0o600))
		t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
		t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", c.service.server.URL)
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, packServiceAuthRef), []byte("sample-token"), 0o600))
		t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", dir)
		gw, err := build(t)
		require.ErrorContains(t, err, "grant")
		require.Nil(t, gw, "startup fails instead of serving a partially installed assignment")
	})
}

func TestPackServiceChatWithoutReservationsRefusesBeforeDispatch(t *testing.T) {
	// No admission controller is wired, so no paid hop can be reserved.
	c := newPackServiceChatBase(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	require.NoError(t, c.install(t, c.document(), nil))
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusServiceUnavailable, "pack_service_unavailable")
	require.Equal(t, 0, c.model.totalCalls())
	require.Zero(t, c.service.count.Load())
	require.Empty(t, c.events)
}

func TestPackServiceParentSpellsTheBoundOrganization(t *testing.T) {
	org := packServiceTestOrg
	cc := &chatContext{invocation: newInvocationIdentity(strings.ToUpper(org), "req", "session", "7", "9", "m")}
	got := packServiceParent(cc, org)
	require.Equal(t, org, got.orgID)
	require.Equal(t, "req", got.clientRequestID)
	require.Equal(t, "session", got.sessionID)
	require.Equal(t, "m", got.modelRequested)
	require.NotEqual(t, cc.invocation.ID(), got.ID(), "the chat request keeps its own identity")

	cc.invocation.orgID = org
	require.Same(t, cc.invocation, packServiceParent(cc, org))
	cc.invocation.orgID = packServiceSecondOrg
	require.Same(t, cc.invocation, packServiceParent(cc, org), "a foreign tenant is never rewritten into the bound one")
	require.Nil(t, packServiceParent(&chatContext{}, org))
}

func TestPackServicePlainTextPredicate(t *testing.T) {
	for body, want := range map[string]bool{
		`{"messages":[{"role":"user","content":"hi"}]}`:                                true,
		`{"messages":[{"role":"assistant","content":null}]}`:                           true,
		`{"tools":[],"messages":[{"role":"user","content":"hi"}]}`:                     true,
		`{"tools":[{"type":"function"}],"messages":[{"role":"user","content":"hi"}]}`:  false,
		`{"messages":[{"role":"tool","content":"result"}]}`:                            false,
		`{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"c"}]}]}`: false,
		`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`:       false,
		`not json`: false,
	} {
		require.Equal(t, want, packServicePlainText([]byte(body)), body)
	}
}
