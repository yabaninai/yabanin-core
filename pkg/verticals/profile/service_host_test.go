package profile

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
)

// Redaction precedes the check and an annotation follows it, so the host's
// position is observable from the text it receives and the metadata staged.
const hostProfile = `{"schema_version":"vertical.profile.v1","pack_id":"example.local","pack_version":"2","region":"GLOBAL","name":"Example","description":"Example service",
"defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["local"],"cross_border_allowed":false,"data_residency":"GLOBAL"},
"program":{"version":2,"requires":{"local_operators":{"min_major":1,"max_major":1}},"services":[` + sampleService + `],
"matchers":{"marker":{"kind":"substring","source":"prompt","fold":"both","collect":"first_rule","terms":["alpha"],"type":"marker","message":"found %q","code":1},
"secret":{"kind":"re2","source":"prompt","collect":"all_occurrences","hint":{"prefix_runes":0,"mask_all_through":0,"suffix":""},"rules":[{"id":"secret","pattern":"token-[0-9]+","replacement":"[redacted]"}]}},
"evaluate":{"reason":"empty","checks":[]},
"transform":{"effect":"advisory","metadata_init":"on_write","steps":[{"op":"redact","matcher":"secret","count_from":"original"},` + sampleCheck + `,{"op":"annotate","matcher":"marker","literals":{"flagged":"yes"}}]},
"report":{"encoding":"json_v1","fields":[{"name":"count","kind":"number","value":0}]}}}`

const hostPrompt = "token-123 alpha"

func loadHostProgram(t *testing.T) (*Pack, *Program) {
	t.Helper()
	dir := t.TempDir()
	p, err := LoadServiceProgram(dir, "example.local", policy.RegionGlobal, pinService(t, dir, hostProfile))
	require.NoError(t, err)
	prog, err := p.Program()
	require.NoError(t, err)
	return p, prog
}

func TestServiceCheckStepRunsThroughHostAtItsPosition(t *testing.T) {
	pack, prog := loadHostProgram(t)
	require.Equal(t, "example.scan", prog.ServiceCheck())
	require.Equal(t, []string{"marker", "secret"}, prog.FindingTypes())
	var seen []verticals.Request
	var decl ServiceDecl
	ctx := WithServiceCheck(t.Context(), func(_ context.Context, d ServiceDecl, in verticals.Request) error {
		decl, seen = d, append(seen, in)
		return nil
	})
	_, out, err := pack.Transform(ctx, verticals.Request{OrgID: "org", Prompt: hostPrompt})
	require.NoError(t, err)
	require.Equal(t, "example.scan", decl.ID)
	require.Equal(t, "mandatory", decl.Effect)
	require.Len(t, seen, 1)
	require.Equal(t, "[redacted] alpha", seen[0].Prompt, "the check sees the text its earlier steps produced")
	require.Equal(t, "org", seen[0].OrgID)
	require.Equal(t, "yes", out.Metadata["flagged"], "later steps still run after a discharged check")
	require.Equal(t, "advisory", out.Metadata["redaction_effect"])
	require.Equal(t, hostPrompt, out.Prompt, "advisory redaction never changes the dispatched text")
}

func TestServiceCheckStepRefusesWithoutHost(t *testing.T) {
	pack, prog := loadHostProgram(t)
	_, out, err := pack.Transform(t.Context(), verticals.Request{Prompt: hostPrompt})
	require.ErrorIs(t, err, ErrCapability)
	require.True(t, out.Deny)
	require.Empty(t, out.Metadata)
	out, _, err = prog.TransformWithCounts(t.Context(), verticals.Request{Prompt: hostPrompt})
	require.ErrorIs(t, err, ErrCapability)
	require.True(t, out.Deny)
}

func TestServiceCheckHostRefusalStopsTheProgram(t *testing.T) {
	pack, _ := loadHostProgram(t)
	refused := errors.New("host refused")
	ctx := WithServiceCheck(t.Context(), func(context.Context, ServiceDecl, verticals.Request) error { return refused })
	_, out, err := pack.Transform(ctx, verticals.Request{Prompt: hostPrompt})
	require.ErrorIs(t, err, refused)
	require.True(t, out.Deny)
	require.Empty(t, out.Metadata, "a refused check stages no annotation")
}

func TestValidateServiceReply(t *testing.T) {
	_, d := serviceResultFixture(t)
	finding := `{"revision":"rev-1","findings":[` + resultFinding + `]}`
	for _, tc := range []struct {
		name, body string
		types      []string
		found      bool
		err        error
	}{
		{"findings", finding, []string{"marker"}, true, nil},
		{"no findings", resultEmpty, []string{"marker"}, false, nil},
		{"no findings without allowed types", resultEmpty, nil, false, nil},
		{"undeclared finding type", finding, []string{"other"}, false, ErrServiceResultSchema},
		{"other revision", `{"revision":"rev-2","findings":[]}`, []string{"marker"}, false, ErrServiceResultVersion},
		{"not findings", `{"ok":1}`, []string{"marker"}, false, ErrServiceResultSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, err := ValidateServiceReply([]byte(tc.body), d, resultRevision, resultText, tc.types, d.ReplyByteCap)
			require.Equal(t, tc.found, found)
			require.ErrorIs(t, err, tc.err)
		})
	}
	_, err := ValidateServiceReply([]byte(resultEmpty), ServiceDecl{}, resultRevision, resultText, nil, 1)
	require.ErrorIs(t, err, ErrProjectionInputSchema)
}
