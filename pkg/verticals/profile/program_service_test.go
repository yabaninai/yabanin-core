package profile

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/verticals"
)

const serviceProfile = `{"schema_version":"vertical.profile.v1","pack_id":"example.local","pack_version":"2","region":"GLOBAL","name":"Example","description":"Example service",
"defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["local"],"cross_border_allowed":false,"data_residency":"GLOBAL"},
"program":{"version":2,"requires":{"local_operators":{"min_major":1,"max_major":1}},"services":[` + sampleService + `],
"evaluate":{"reason":"empty","checks":[]},"transform":{"metadata_init":"on_write","steps":[` + sampleCheck + `]},
"report":{"encoding":"json_v1","fields":[{"name":"count","kind":"number","value":0}]}}}`

const sampleCheck = `{"op":"service_check","service_id":"example.scan"}`
const sampleService = `{"id":"example.scan","capability":"remote_evaluate","min_major":1,"max_major":2,
"input":{"id":"input.v1","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
"output":{"id":"output.v1","sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
"projection":{"field":"prompt","wire":"text","type":"string"},"channel":"chat_input_text","deadline":"250ms",
"request_byte_cap":4096,"reply_byte_cap":1024,"max_in_flight":2,"max_cost":0,"effect":"mandatory"}`

func pinService(t *testing.T, dir, raw string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "example.local.json"), []byte(raw), 0600))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
}

func TestPinnedServiceSnapshot(t *testing.T) {
	dir := t.TempDir()
	pin := pinService(t, dir, serviceProfile)
	p, err := Load(dir, "example.local", "GLOBAL", pin)
	require.Nil(t, p)
	require.ErrorIs(t, err, ErrCapability)
	host := defaultCapabilities()
	host.remoteEvaluate = 2
	p, err = load(dir, "example.local", "GLOBAL", pin, false, host)
	require.NoError(t, err)
	prog, err := p.Program()
	require.NoError(t, err)
	require.Equal(t, "example.scan", prog.ServiceCheck())
	decls := prog.Services()
	require.Len(t, decls, 1)
	require.Equal(t, "example.scan", decls[0].ID)
	require.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", decls[0].Input.SHA256)
	require.Equal(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", decls[0].Output.SHA256)
	decls[0].ID = "other"
	pinService(t, dir, strings.Replace(serviceProfile, "250ms", "251ms", 1))
	p, err = load(dir, "example.local", "GLOBAL", pin, false, host)
	require.Nil(t, p)
	require.ErrorIs(t, err, ErrDigestMismatch)
	require.Equal(t, "example.scan", prog.Services()[0].ID)
	out, _, err := prog.TransformWithCounts(t.Context(), verticals.Request{Prompt: "sample"})
	require.True(t, out.Deny)
	require.ErrorIs(t, err, ErrCapability)
}

func TestInvalidServiceAdmission(t *testing.T) {
	for _, tc := range []struct{ from, to, reason string }{
		{sampleService, sampleService + "," + sampleService, "duplicate id"},
		{`"id":"example.scan"`, `"id":"example.scan","url":"PRIVATE"`, "unknown member"},
		{`"id":"input.v1"`, `"id":"input.v1","credential":"PRIVATE"`, "unknown member"},
		{`"field":"prompt"`, `"field":"prompt","host":"PRIVATE"`, "unknown member"},
		{`"service_id":"example.scan"`, `"service_id":"example.scan","executable":"PRIVATE"`, "invalid members"},
		{sampleService, "", "undeclared service"},
		{`"service_id":"example.scan"`, `"service_id":"absent"`, "undeclared service"},
		{sampleCheck, sampleCheck + "," + sampleCheck, "multiple service_check"},
		{`"field":"prompt"`, `"field":"metadata.*"`, "projection"},
		{`"field":"prompt"`, `"field":"org_id"`, "projection"},
		{`"wire":"text"`, `"wire":"body.*"`, "projection"},
		{`"type":"string"`, `"type":"number"`, "projection"},
		{`"chat_input_text"`, `"tools"`, "channel"},
		{`"mandatory"`, `"allow"`, "effect"},
		{`"250ms"`, `"0s"`, "deadline"},
		{`"250ms"`, `"31s"`, "deadline"},
		{`"max_cost":0`, `"max_cost":-1`, "max_cost"},
		{`"max_cost":0,`, ``, "max_cost"},
		{`"request_byte_cap":4096`, `"request_byte_cap":1048577`, "request_byte_cap"},
		{`"reply_byte_cap":1024`, `"reply_byte_cap":0`, "reply_byte_cap"},
		{`"max_in_flight":2`, `"max_in_flight":65`, "max_in_flight"},
		{`"sha256":"a`, `"sha256":"A`, "input.sha256"},
		{`"remote_evaluate"`, `"local_operators"`, "services[0].capability"},
		{`"min_major":1,"max_major":2`, `"min_major":3,"max_major":4`, "remote_evaluate requires [3,4]"},
		{`"version":2`, `"version":1`, "program.version"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			dir := t.TempDir()
			raw := strings.Replace(serviceProfile, tc.from, tc.to, 1)
			raw = strings.Replace(raw, `"encoding":"json_v1"`, `"encoding":"bad"`, 1)
			host := defaultCapabilities()
			host.remoteEvaluate = 2
			p, err := load(dir, "example.local", "GLOBAL", pinService(t, dir, raw), false, host)
			require.Nil(t, p)
			require.ErrorIs(t, err, ErrInvalid)
			require.ErrorContains(t, err, tc.reason)
			require.NotContains(t, err.Error(), "PRIVATE")
		})
	}
}

func TestV1ServiceCheckRejectedBeforeMatcherCompilation(t *testing.T) {
	dir := t.TempDir()
	raw := strings.NewReplacer(
		`"version":2`, `"version":1`,
		`"services":[`+sampleService+`],`, `"matchers":{"broken":{"kind":"bad"}},`,
	).Replace(serviceProfile)
	p, err := Load(dir, "example.local", "GLOBAL", pinService(t, dir, raw))
	require.Nil(t, p)
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorContains(t, err, "transform.steps[0].service_check: requires program version 2")
}

func TestServiceDeclarationWithoutCheck(t *testing.T) {
	dir := t.TempDir()
	raw := strings.NewReplacer(sampleCheck, "", `"mandatory"`, `"advisory"`).Replace(serviceProfile)
	host := defaultCapabilities()
	host.remoteEvaluate = 1
	p, err := load(dir, "example.local", "GLOBAL", pinService(t, dir, raw), false, host)
	require.NoError(t, err)
	prog, err := p.Program()
	require.NoError(t, err)
	require.Empty(t, prog.ServiceCheck())
	require.Equal(t, "advisory", prog.Services()[0].Effect)
}
