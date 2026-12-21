package cli

// The activation seeds pin how a service check is installed at startup and
// what it decides for a chat request: the startup outcomes, the selection and
// declaration rules, the verdict classes, and the dispatch and settlement
// outcomes.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	apierrors "github.com/reireirei/yabanin/pkg/errors"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func fuzzSeedPackServiceActivation(f *fuzzSeedRegistrar) {
	sbGapDispatch(f,
		packServiceSeedStartupInstallsSnapshot,
		packServiceSeedStartupRefusals,
		packServiceSeedSelectionSkipsOtherPacks,
		packServiceSeedStartupWiringRefuses,
		packServiceSeedRuntimeRefusesAllowList,
		packServiceSeedMandatoryOutcomes,
		packServiceSeedAdvisoryCoverage,
		packServiceSeedUnassignedAndDisabled,
		packServiceSeedUnsupportedRequests,
		packServiceSeedRefusalsBeforeSend,
		packServiceSeedSettlementFailureKeepsVerdict,
		packServiceSeedVerdictClasses,
		packServiceSeedParentIdentity,
	)
}

// packServiceSeedSealedBody is the request the chat fixture seals for its prompt.
// A var, not a const: it is asserted byte for byte, not as a JSON document.
var packServiceSeedSealedBody = `{"text":"hello"}`

// packServiceSeedLocalProgram declares a service but requests no check for it.
const packServiceSeedLocalProgram = `{"schema_version":"vertical.profile.v1","pack_id":"local_only.profile","pack_version":"1","region":"GLOBAL","name":"Fixture","description":"Synthetic local program",
"defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["local"],"cross_border_allowed":false,"data_residency":"GLOBAL"},
"program":{"version":2,"requires":{"local_operators":{"min_major":1,"max_major":1}},"services":[
{"id":"local.check","capability":"remote_evaluate","min_major":1,"max_major":1,
"input":{"id":"service.text-input.v1","sha256":"190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"},
"output":{"id":"service.findings.v1","sha256":"2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"},
"projection":{"field":"prompt","wire":"text","type":"string"},"channel":"chat_input_text","deadline":"5s",
"request_byte_cap":64,"reply_byte_cap":1024,"max_in_flight":2,"max_cost":100000,"effect":"advisory"}],
"evaluate":{"reason":"empty","checks":[]},
"transform":{"metadata_init":"on_write","steps":[]},
"report":{"encoding":"json_v1","fields":[{"name":"count","kind":"number","value":0}]}}}`

// packServiceSeedEnable loads one program profile from its raw document and
// enables it for the organization.
func packServiceSeedEnable(t *testing.T, gw *gateway, org, packID, raw string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, packID+".json"), []byte(raw), 0o600))
	pack, err := profile.LoadServiceProgram(dir, packID, "GLOBAL", fmt.Sprintf("%x", sha256.Sum256([]byte(raw))))
	require.NoError(t, err)
	require.NoError(t, gw.verticalReg.Register(pack))
	require.NoError(t, gw.verticalReg.EnableFor(org, packID))
}

func packServiceSeedStartupInstallsSnapshot(t *testing.T, _ string) {
	t.Helper()
	c := newPackServiceChat(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audit.check/v1" {
			packServiceTestReply(packServiceAuditFinding)(w, r)
			return
		}
		packServiceTestReply(packServiceNoFindings)(w, r)
	})
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	c.assign(t, packServiceSecondOrg, "audit.check", "audit-term", "mandatory", "5s")
	pack, ok := c.gw.verticalReg.Get("scan.check.profile").(*profile.Pack)
	require.True(t, ok)
	program, err := pack.Program()
	require.NoError(t, err)
	require.Equal(t, program.Services()[0], packServiceDeclaration(program, program.ServiceCheck()))
	require.Equal(t, profile.ServiceDecl{}, packServiceDeclaration(program, "audit.check"), "an undeclared check has no declaration")
	// Both bindings name one credential, which is read once.
	require.NoError(t, c.install(t, c.document(), nil))
	require.Len(t, c.gw.packServices.assignments, 2)
	installed := c.gw.packServices.assignments[packServiceTestOrg]
	require.Equal(t, "scan.check", installed.decl.ID)
	require.Equal(t, []string{"marker"}, installed.types)
	token, err := c.gw.packServices.credentials[packServiceAuthRef]()
	require.NoError(t, err)
	require.Equal(t, "sample-token", token)
	binding, err := c.gw.packServices.services.ResolveService(t.Context(), packServiceTestOrg, "scan.check")
	require.NoError(t, err)
	require.Equal(t, packServiceAuthRef, binding.CredentialRef)
	// Each organization is checked by its own service.
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "clean", rec.Header().Get(packServiceCoverageHeader))
	requirePackServiceCode(t, packServiceChatPost(t, c.gw, packServiceSecondOrg, packServiceChatBody), http.StatusForbidden, "pack_service_match")
	require.Equal(t, 1, c.model.totalCalls(), "only the clean fixture reaches the model")
	require.EqualValues(t, 2, c.service.count.Load())
	scan := receivePackServiceTest(t, c.service.requests)
	require.Equal(t, "/scan.check/v1", scan.path)
	audit := receivePackServiceTest(t, c.service.requests)
	require.Equal(t, "/audit.check/v1", audit.path)
	require.Equal(t, packServiceSeedSealedBody, audit.body, "only the declared prompt is sealed into the request")
}

func packServiceSeedStartupRefusals(t *testing.T, _ string) {
	t.Helper()
	scan := func(t *testing.T, c *packServiceChat) {
		t.Helper()
		c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	}
	document := func(transform ...func(string) string) func(*packServiceChat) string {
		return func(c *packServiceChat) string { return c.document(transform...) }
	}
	replace := func(from, to string) func(string) string {
		return func(rows string) string { return strings.Replace(rows, from, to, 1) }
	}
	for _, tc := range []struct {
		name     string
		bind     func(*testing.T, *packServiceChat)
		document func(*packServiceChat) string
		arrange  func(*testing.T)
		want     string
	}{
		{name: "malformed document", bind: scan, document: func(*packServiceChat) string { return `{` }, want: "pack services"},
		{name: "second binding for a bound organization", bind: scan, want: "exceeds grant",
			document: func(c *packServiceChat) string {
				rows := strings.Join(c.bindings, ",")
				return `{"bindings":[` + rows + "," + strings.Replace(rows, `"id":"scan.check"`, `"id":"audit.check"`, 1) + `]}`
			}},
		{name: "several checks for one organization", bind: func(t *testing.T, c *packServiceChat) {
			t.Helper()
			scan(t, c)
			c.assign(t, packServiceTestOrg, "audit.check", "audit-term", "advisory", "5s")
		}, document: document(), want: "several service checks"},
		{name: "binding without a verified profile", bind: scan, document: document(replace(packServiceTestOrg, packServiceSecondOrg)), want: "exceeds grant"},
		{name: "binding above its declaration", bind: scan, document: document(replace(`"request_byte_cap":64`, `"request_byte_cap":128`)), want: "exceeds grant"},
		{name: "credentials directory unset", bind: scan, document: document(), want: "credentials directory unavailable",
			arrange: func(t *testing.T) {
				t.Helper()
				t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", "")
			}},
		{name: "credential missing", bind: scan, document: document(), want: "credential",
			arrange: func(t *testing.T) {
				t.Helper()
				t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", t.TempDir())
			}},
		{name: "credential is not a bearer token", bind: scan, document: document(), want: "credential",
			arrange: func(t *testing.T) {
				t.Helper()
				packServiceWriteCredential(t, "not a token")
			}},
		{name: "origin not allow-listed", bind: scan, document: document(), want: "is an IP literal",
			arrange: func(t *testing.T) {
				t.Helper()
				t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
			tc.bind(t, c)
			require.ErrorContains(t, c.install(t, tc.document(c), tc.arrange), tc.want)
			require.Nil(t, c.gw.packServices, "a refused snapshot installs nothing")
		})
	}
}

func packServiceSeedSelectionSkipsOtherPacks(t *testing.T, _ string) {
	t.Helper()
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	plain := &rt04MaskVertical{}
	require.NoError(t, c.gw.verticalReg.Register(plain))
	require.NoError(t, c.gw.verticalReg.EnableFor(packServiceTestOrg, plain.ID()))
	packServiceSeedEnable(t, c.gw, packServiceTestOrg, "local_only.profile", packServiceSeedLocalProgram)
	require.NoError(t, c.install(t, c.document(), nil))
	require.Equal(t, "scan.check", c.gw.packServices.assignments[packServiceTestOrg].decl.ID,
		"a pack without a program, and a program without a check, are not service checks")
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "clean", rec.Header().Get(packServiceCoverageHeader))
	// Without a registry or pins nothing is selected, so no binding has a grant.
	none, err := packServiceSelection(nil, nil, packServiceTestOrg)
	require.NoError(t, err)
	require.Equal(t, packServiceAssignment{}, none)
	unassigned, err := packServiceAssignments(nil, nil, []config.PackService{{OrgID: packServiceTestOrg}})
	require.NoError(t, err)
	require.Empty(t, unassigned)
}

func packServiceSeedStartupWiringRefuses(t *testing.T, _ string) {
	t.Helper()
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	unassigned := strings.Replace(c.document(), packServiceTestOrg, packServiceSecondOrg, 1)
	name := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(name, []byte(unassigned), 0o600))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, packServiceAuthRef), []byte("sample-token"), 0o600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", c.service.server.URL)
	t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", dir)
	cfg := newGatewayConfig("header", "startup-test-key", "")
	gw, err := buildGateway(cfg, nil, nil, fuzzDiscardLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.ErrorContains(t, err, "grant")
	require.Nil(t, gw, "startup fails instead of serving a partially installed assignment")
	t.Setenv("YABANIN_PACK_SERVICES_FILE", "")
	gw, err = buildGateway(cfg, nil, nil, fuzzDiscardLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.NoError(t, err)
	require.Nil(t, gw.packServices, "an unset file installs nothing")
}

// packServiceSeedRuntimeRefusesAllowList covers the builder's own guard. The
// loader refuses an unparseable allow-list before any row reaches the builder,
// so the posture hands the builder rows that loader accepted. The fuzzed text
// is a setting no origin list can contain.
func packServiceSeedRuntimeRefusesAllowList(t *testing.T, text string) {
	t.Helper()
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	name := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(name, []byte(c.document()), 0o600))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, packServiceAuthRef), []byte("sample-token\n"), 0o600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
	t.Setenv("YABANIN_PACK_SERVICE_CREDENTIALS_DIR", dir)
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", c.service.server.URL)
	rows, err := c.gw.cfg.PackServices()
	require.NoError(t, err)
	var lists []config.PackServiceAllowedOrigins
	t.Cleanup(swapFor(&packServiceTransportFor, func(allowed config.PackServiceAllowedOrigins) *packServiceTransport {
		lists = append(lists, allowed)
		return c.service.transportWith(allowed)
	}))
	w := &gatewayWiring{cfg: c.gw.cfg, l: c.gw.log}
	runtime, err := buildPackServiceRuntime(w, c.gw, rows)
	require.NoError(t, err)
	require.NotNil(t, runtime, "the listed origin builds the whole snapshot")
	require.True(t, lists[0].AdmitsDial(strings.TrimPrefix(c.service.server.URL, "https://")),
		"the transport re-checks the operator's list at every dial")

	for _, tc := range []struct{ setting, reason string }{
		{setting: text, reason: "expected HTTPS origin without path"},
		{setting: "https://*.example.test", reason: "wildcard origin forbidden"},
		{setting: c.service.server.URL + ",", reason: "expected an origin"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", tc.setting)
			runtime, err := buildPackServiceRuntime(w, c.gw, rows)
			require.ErrorContains(t, err, "pack services: YABANIN_PACK_SERVICE_ALLOWED_ORIGINS")
			require.ErrorContains(t, err, tc.reason)
			require.Nil(t, runtime, "an unparseable allow-list installs no runtime")
			require.Len(t, lists, 1, "and builds no transport")
		})
	}
}

func packServiceSeedMandatoryOutcomes(t *testing.T, _ string) {
	t.Helper()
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
			require.Equal(t, packServiceSeedSealedBody, arrival.body, "only the declared prompt is sealed into the request")
			require.Equal(t, []string{"Bearer sample-token"}, arrival.headers.Values("Authorization"))
			c.requireHop(t, packServiceTestOrg, tc.receipt)
		})
	}
}

func packServiceSeedAdvisoryCoverage(t *testing.T, _ string) {
	t.Helper()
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

func packServiceSeedUnassignedAndDisabled(t *testing.T, _ string) {
	t.Helper()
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

func packServiceSeedUnsupportedRequests(t *testing.T, _ string) {
	t.Helper()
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
			requirePackServiceCode(t, packServiceChatPost(t, c.gw, packServiceTestOrg, tc.body), tc.status, "pack_service_unsupported")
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

func packServiceSeedRefusalsBeforeSend(t *testing.T, _ string) {
	t.Helper()
	reply := packServiceTestReply(packServiceNoFindings)
	for _, tc := range []struct {
		name    string
		build   func(*testing.T) *packServiceChat
		blocked bool
	}{
		{name: "no admission controller", build: func(t *testing.T) *packServiceChat {
			t.Helper()
			return newPackServiceChatBase(t, reply)
		}},
		{name: "durable start refused", build: func(t *testing.T) *packServiceChat {
			t.Helper()
			c := newPackServiceChat(t, reply)
			// The service hop's start is the first durable write of the request.
			c.gw.invocations = &fakeInvocationStore{admitErr: io.EOF}
			return c
		}},
		{name: "service target refused", blocked: true, build: func(t *testing.T) *packServiceChat {
			t.Helper()
			c := newPackServiceChat(t, reply)
			t.Cleanup(swapFor(&packServiceTransportFor, func(config.PackServiceAllowedOrigins) *packServiceTransport { return c.service.transport(t, false) }))
			return c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.build(t)
			c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
			require.NoError(t, c.install(t, c.document(), nil))
			requirePackServiceCode(t, packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody), http.StatusServiceUnavailable, "pack_service_unavailable")
			require.Equal(t, 0, c.model.totalCalls())
			require.Zero(t, c.service.count.Load())
			if tc.blocked {
				// A send refused by the transport still settles its hop as blocked.
				require.Zero(t, c.service.conns.Load())
				c.requireHop(t, packServiceTestOrg, eventpub.PackServiceBlocked)
			} else {
				require.Empty(t, c.events, "nothing was dispatched, so nothing is accounted")
			}
		})
	}
}

// packServiceSeedTerminalLoss refuses every terminal write of a service hop.
type packServiceSeedTerminalLoss struct{ fakeInvocationStore }

func (s *packServiceSeedTerminalLoss) RecordTerminalFacts(ctx context.Context, rec terminalFactsRecord) error {
	if rec.Fields["endpoint"] != "pack_service" {
		return s.fakeInvocationStore.RecordTerminalFacts(ctx, rec)
	}
	return io.EOF
}

func packServiceSeedSettlementFailureKeepsVerdict(t *testing.T, _ string) {
	t.Helper()
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	require.NoError(t, c.install(t, c.document(), nil))
	// Only the service hop's terminal write fails, however often it is retried.
	store := &packServiceSeedTerminalLoss{}
	c.gw.invocations = store
	var logs bytes.Buffer
	c.gw.log = slog.New(slog.NewTextHandler(&logs, nil))
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "clean", rec.Header().Get(packServiceCoverageHeader), "a failed settlement never changes the send's verdict")
	require.Equal(t, 1, c.model.totalCalls())
	require.EqualValues(t, 1, c.service.count.Load())
	require.Contains(t, logs.String(), "pack service settlement failed")
	require.Contains(t, logs.String(), "service_id=scan.check")
	for _, ev := range c.events {
		require.NotEqual(t, "pack_service", ev.Endpoint, "a terminal that did not commit is not published")
	}
	for _, facts := range store.facts {
		require.NotEqual(t, "pack_service", facts.Fields["endpoint"], "the hop's terminal is not recorded")
	}
}

func packServiceSeedVerdictClasses(t *testing.T, _ string) {
	t.Helper()
	unavailable := packServiceRefusalUnavailable
	for _, tc := range []struct {
		name     string
		out      packServiceOutcome
		err      error
		coverage packServiceCoverage
		reason   packServiceReason
		status   int
		errType  string
	}{
		{name: "nothing dispatched", err: errPackServiceBinding, reason: unavailable,
			status: http.StatusServiceUnavailable, errType: apierrors.ErrorCodeServiceUnavailable},
		{name: "no finding", out: packServiceOutcome{state: packServiceSucceeded, match: packServiceMatchNone}, coverage: packServiceCovered},
		{name: "finding", out: packServiceOutcome{state: packServiceSucceeded, match: packServiceMatchFound}, reason: packServiceRefusalMatch,
			status: http.StatusForbidden, errType: apierrors.ErrorCodePermissionDenied},
		{name: "deadline", out: packServiceOutcome{state: packServiceAttemptFailed, err: context.DeadlineExceeded}, reason: packServiceRefusalTimeout,
			status: http.StatusServiceUnavailable, errType: apierrors.ErrorCodeServiceUnavailable},
		{name: "refused before the dial", out: packServiceOutcome{err: errPackServiceSaturated}, reason: unavailable,
			status: http.StatusServiceUnavailable, errType: apierrors.ErrorCodeServiceUnavailable},
		{name: "invalid reply", out: packServiceOutcome{state: packServiceAttemptFailed, err: errPackServiceValidation}, reason: packServiceRefusalInvalidReply,
			status: http.StatusServiceUnavailable, errType: apierrors.ErrorCodeServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coverage, reason := packServiceVerdict(tc.out, tc.err)
			require.Equal(t, tc.coverage, coverage)
			require.Equal(t, tc.reason, reason)
			if tc.reason == "" {
				return
			}
			refusal := newPackServiceRefusal(tc.reason)
			require.Equal(t, tc.reason, refusal.reason)
			require.Equal(t, tc.status, refusal.status)
			require.Equal(t, tc.errType, refusal.errType)
			require.NotEmpty(t, refusal.message)
		})
	}
}

func packServiceSeedParentIdentity(t *testing.T, _ string) {
	t.Helper()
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
	// A mandatory assignment answers with the refusal; an advisory one keeps none.
	refusal := newPackServiceRefusal(packServiceRefusalMatch)
	require.Same(t, refusal, packServiceMandatory(profile.ServiceDecl{Effect: "mandatory"}, refusal))
	require.Nil(t, packServiceMandatory(profile.ServiceDecl{Effect: "advisory"}, refusal))
}
