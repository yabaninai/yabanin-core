package resolver_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

const orgA = "aaa01111-1111-4111-8111-111111111111"
const orgB = "bbb02222-2222-4222-8222-222222222222"
const pinI = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const pinO = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const binding = `{"org_id":"` + orgA + `","id":"sample","target":"node","revision":"one","method":"POST","origin":"https://a.example.test","path":"/check","enabled":true,"operation":"chat_input_text","purpose":"check","data_class":"sample","recipient_role":"processor","permitted_fields":["prompt"],"processing_location":"SG","storage_location":"SG","evidence_expires":"2030-01-01T00:00:00Z","input":{"id":"i","sha256":"` + pinI + `"},"output":{"id":"o","sha256":"` + pinO + `"},"credential_ref":"cred-a","deadline":"100ms","request_byte_cap":64,"reply_byte_cap":256,"max_in_flight":1,"max_cost":0}`

func readBindings(t *testing.T, rows ...string) ([]config.PackService, error) {
	t.Helper()
	name := filepath.Join(t.TempDir(), "services.json")
	require.NoError(t, os.WriteFile(name, []byte(`{"bindings":[`+strings.Join(rows, ",")+`]}`), 0600))
	t.Setenv("YABANIN_PACK_SERVICES_FILE", name)
	return (config.Gateway{}).PackServices()
}

func TestPackServiceFileRefusals(t *testing.T) {
	for _, tc := range []struct{ from, to, reason string }{
		{`"id":"sample"`, `"id":"sample","id":"other"`, "duplicate"}, {`"id":"sample"`, `"id":"sample","alias":"other"`, "unknown member"},
		{orgA, strings.ToUpper(orgA), "canonical org UUID"}, {"https://a.example.test", "https://secret@a.example.test", "userinfo"}, {"https://a.example.test", "https://a.example.test?", "query"},
		{"/check", "/check#", "path"}, {"\"node\"", "\"https://a.example.test\"", "target"}, {binding, binding + "," + binding, "duplicate binding"},
	} {
		rows, err := readBindings(t, strings.Replace(binding, tc.from, tc.to, 1))
		require.ErrorContains(t, err, tc.reason)
		require.Empty(t, rows)
	}
}

func grant(org, id string) (resolver.ServiceGrant, bool) {
	return resolver.ServiceGrant{Declaration: profile.ServiceDecl{ID: id, Channel: "chat_input_text", Input: profile.SchemaPin{ID: "i", SHA256: pinI}, Output: profile.SchemaPin{ID: "o", SHA256: pinO}, Projection: profile.ServiceProjection{Field: "prompt", Wire: "text", Type: "string"}, Deadline: time.Second, RequestByteCap: 64, ReplyByteCap: 256, MaxInFlight: 2, MaxCost: 1}, Purpose: "check", DataClass: "sample", RecipientRole: "processor", Locations: []string{"SG"}}, org == orgA || org == orgB
}

func TestScopedPackService(t *testing.T) {
	b := strings.NewReplacer(orgA, orgB, "a.example.test", "b.example.test", `"one"`, `"two"`).Replace(binding)
	rows, err := readBindings(t, binding, b, strings.Replace(binding, `"id":"sample"`, `"id":"only-a"`, 1))
	require.NoError(t, err)
	r, err := resolver.NewServiceResolver(rows, grant, func() time.Time { return time.Unix(1, 0) })
	require.NoError(t, err)
	rows[0].PermittedFields[0] = "identity"
	for _, tc := range []struct{ org, origin, revision string }{{orgA, "https://a.example.test", "one"}, {orgB, "https://b.example.test", "two"}, {orgA, "https://a.example.test", "one"}} {
		got, err := r.ResolveService(t.Context(), tc.org, "sample")
		require.NoError(t, err)
		require.Equal(t, tc.origin, got.Origin)
		require.Equal(t, tc.revision, got.Revision)
		require.Equal(t, []string{"prompt"}, got.PermittedFields)
		got.PermittedFields[0] = "identity"
	}
	assertServiceDenied(t, r, orgB, "only-a", resolver.ErrUnknownService)
	assertServiceDenied(t, r, strings.ToUpper(orgA), "sample", resolver.ErrUnknownServiceOrg)
}

func assertServiceDenied(t *testing.T, r *resolver.ServiceResolver, org, id string, want error) {
	t.Helper()
	lookups := 0
	lookup := func(ref string) { require.NotEmpty(t, ref); lookups++ }
	got, err := r.ResolveService(t.Context(), org, id)
	if got.CredentialRef != "" {
		lookup(got.CredentialRef)
	}
	require.ErrorIs(t, err, want)
	require.Equal(t, resolver.ServiceBinding{}, got)
	require.Zero(t, lookups)
}

func TestServiceDenialsAtPinnedOrigin(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		err      error
	}{
		{`"storage_location":"SG"`, `"storage_location":"JP"`, resolver.ErrServiceLocation}, {`"processing_location":"SG"`, `"processing_location":"GLOBAL"`, resolver.ErrServiceLocation}, {`"processing_location":"SG"`, `"processing_location":""`, resolver.ErrServiceLocation}, {"2030-01-01", "2029-01-01", resolver.ErrServiceEvidenceExpired}, {`"enabled":true`, `"enabled":false`, resolver.ErrServiceDisabled},
	} {
		rows, err := readBindings(t, strings.Replace(binding, tc.from, tc.to, 1))
		require.NoError(t, err)
		r, err := resolver.NewServiceResolver(rows, grant, func() time.Time { return time.Date(2029, 1, 1, 0, 0, 0, 0, time.UTC) })
		require.NoError(t, err)
		assertServiceDenied(t, r, orgA, "sample", tc.err)
	}
}

func TestServiceRejectsGrantedUnknownLocation(t *testing.T) {
	grantUnknown := func(org, id string) (resolver.ServiceGrant, bool) {
		g, ok := grant(org, id)
		g.Locations = append(g.Locations, "ZZ")
		return g, ok
	}
	for _, field := range []string{"processing_location", "storage_location"} {
		t.Run(field, func(t *testing.T) {
			rows, err := readBindings(t, strings.Replace(binding, `"`+field+`":"SG"`, `"`+field+`":"ZZ"`, 1))
			require.NoError(t, err)
			r, err := resolver.NewServiceResolver(rows, grantUnknown, func() time.Time { return time.Unix(1, 0) })
			require.NoError(t, err)
			assertServiceDenied(t, r, orgA, "sample", resolver.ErrServiceLocation)
		})
	}
}

func TestServiceGrantMismatch(t *testing.T) {
	for _, tc := range [][2]string{{"64,", "65,"}, {"256,", "257,"}, {"100ms", "2s"}, {`"max_in_flight":1`, `"max_in_flight":3`}, {`"max_cost":0`, `"max_cost":2`}, {pinI, pinO}, {`"id":"o"`, `"id":"q"`}, {`["prompt"]`, `["identity"]`}, {`"processor"`, `"other"`}} {
		rows, err := readBindings(t, strings.Replace(binding, tc[0], tc[1], 1))
		require.NoError(t, err)
		r, err := resolver.NewServiceResolver(rows, grant, time.Now)
		require.ErrorContains(t, err, "grant")
		require.Nil(t, r)
	}
}

func TestServiceResolverRefusals(t *testing.T) {
	rows, err := readBindings(t, binding)
	require.NoError(t, err)
	invalid := rows[0]
	invalid.Deadline = 0
	unassigned := func(_, _ string) (resolver.ServiceGrant, bool) { return resolver.ServiceGrant{}, false }
	for _, tc := range []struct {
		name, reason string
		rows         []config.PackService
		grant        func(org, id string) (resolver.ServiceGrant, bool)
	}{
		{"invalid binding", "invalid deadline", []config.PackService{invalid}, grant},
		{"missing grant", "service grant unavailable", rows, nil},
		{"unassigned organization", "exceeds grant", rows, unassigned},
		{"duplicate binding", "duplicate service binding", []config.PackService{rows[0], rows[0]}, grant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := resolver.NewServiceResolver(tc.rows, tc.grant, time.Now)
			require.ErrorContains(t, err, tc.reason)
			require.Nil(t, r)
		})
	}
}

func TestServiceResolverDefaultClockDeniesExpiredEvidence(t *testing.T) {
	rows, err := readBindings(t, strings.Replace(binding, "2030-01-01T00:00:00Z", "2000-01-01T00:00:00Z", 1))
	require.NoError(t, err)
	r, err := resolver.NewServiceResolver(rows, grant, nil)
	require.NoError(t, err)
	assertServiceDenied(t, r, orgA, "sample", resolver.ErrServiceEvidenceExpired)
}

func TestServiceResolveRefusesCancelledContext(t *testing.T) {
	rows, err := readBindings(t, binding)
	require.NoError(t, err)
	r, err := resolver.NewServiceResolver(rows, grant, func() time.Time { return time.Unix(1, 0) })
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := r.ResolveService(ctx, orgA, "sample")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, resolver.ServiceBinding{}, got)
}

func TestServiceDenialText(t *testing.T) {
	for denial, want := range map[resolver.ServiceDenial]string{
		resolver.ErrUnknownServiceOrg:      "unknown service organization",
		resolver.ErrUnknownService:         "unknown logical service",
		resolver.ErrServiceDisabled:        "service binding disabled",
		resolver.ErrServiceLocation:        "service location not permitted",
		resolver.ErrServiceEvidenceExpired: "service location evidence absent or expired",
	} {
		require.Equal(t, want, denial.Error())
	}
}
