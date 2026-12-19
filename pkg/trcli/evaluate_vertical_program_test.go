package trcli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

const previewProgram = `"program":{"version":1,"state":{"allowed":{"kind":"string_set","empty":"allow"}},"matchers":{"tag":{"kind":"re2","source":"prompt","collect":"all_occurrences","hint":{"prefix_runes":0,"mask_all_through":0,"suffix":"*"},"rules":[{"id":"tag","pattern":"abc","replacement":"xyz"}]}},"estimate":{"field":"model_requested","divisor":1,"scale":1,"default_limit":0,"fallback":1,"rows":[{"key":"tiny","unit":"u","rate":1}]},"evaluate":{"reason":"empty","checks":[]},"transform":{"effect":"mandatory","metadata_init":"on_write","steps":[{"op":"require_member","state":"allowed","field":"model_requested","message":"not allowed %q"},{"op":"redact","matcher":"tag","count_from":"original"},{"op":"substitute_if_over","fraction":1,"missing_current":2,"metadata":[]}]},"report":{"encoding":"json_v1","fields":[{"name":"n","kind":"number","value":1}]}}}`

func programFixture(t *testing.T, program, version string) verticalTestPack {
	t.Helper()
	edu, _ := verticalFixtures(t)
	header, _, _ := strings.Cut(edu.document(t), `"transform":`)
	header = strings.Replace(header, `"pack_version": "1"`, `"pack_version": "`+version+`"`, 1)
	program = strings.Replace(program, `"version":1`, `"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1},"cost_records":{"min_major":1,"max_major":1}}`, 1)
	return edu.revision(t, header+program, version)
}

func TestVerticalProgramDenial(t *testing.T) {
	f := programFixture(t, previewProgram, "1")
	pack, err := profile.Load(f.dir, f.id, policy.Region(f.region), f.digest)
	require.NoError(t, err)
	r, err := pack.Program()
	require.NoError(t, err)
	require.NoError(t, r.Add("allowed", "only"))
	out, err := previewVertical(t.Context(), pack, f.digest, verticals.Request{ModelRequested: "wrong"})
	require.NoError(t, err)
	require.True(t, out.Denied)
	require.Equal(t, `not allowed "wrong"`, out.Reason)
	require.Nil(t, out.Metadata)
}

func TestVerticalProgramCompare(t *testing.T) {
	doc := strings.Replace(previewProgram, `"metadata":[]`, `"metadata":[{"name":"chosen","kind":"model"},{"name":"note","kind":"string","value":"METADATA_CANARY"}]`, 1)
	a := programFixture(t, strings.Replace(doc, `"tiny"`, `"MODEL_CANARY_A"`, 1), "1")
	b := programFixture(t, strings.NewReplacer(`"xyz"`, `"uvw"`, `"tiny"`, `"MODEL_CANARY_B"`).Replace(doc), "2")
	var out, stderr bytes.Buffer
	err := runVerticalPreview(strings.NewReader(`{"prompt":"PROMPT_CANARY abc"}`), &out, &stderr, b.comparedTo(a))
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	for _, key := range []string{"decision_changed", "prompt_changed", "model_changed"} {
		require.Equal(t, true, got[key])
	}
	for _, private := range []string{"METADATA_CANARY", "MODEL_CANARY", "PROMPT_CANARY", `"metadata"`} {
		require.NotContains(t, out.String(), private)
	}
	require.Equal(t, map[string]any{"tag": float64(1)}, got["finding_counts"])
}

func TestVerticalProgramRuntimeFailure(t *testing.T) {
	f := programFixture(t, strings.Replace(previewProgram, `"xyz"`, `"abc"`, 1), "1")
	var out, stderr bytes.Buffer
	err := runVerticalPreview(strings.NewReader(`{"prompt":"abc"}`), &out, &stderr, f.args())
	require.ErrorContains(t, err, "program execution failed")
	require.Empty(t, out.String())
}

func TestVerticalProgramMetadataOnlyComparison(t *testing.T) {
	doc := strings.Replace(previewProgram, `"metadata":[]`, `"metadata":[{"name":"private_key_canary","kind":"string","value":"private_value_canary"}]`, 1)
	a := programFixture(t, doc, "1")
	b := programFixture(t, strings.Replace(doc, "private_value_canary", "previous_value_canary", 1), "2")
	var out, stderr bytes.Buffer
	require.NoError(t, runVerticalPreview(strings.NewReader(`{"prompt":"abc"}`), &out, &stderr, b.comparedTo(a)))
	var got map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Equal(t, true, got["decision_changed"])
	require.Equal(t, false, got["prompt_changed"])
	require.Equal(t, false, got["model_changed"])
	require.NotContains(t, out.String(), "canary")
}

func TestVerticalProgramReasonOnlyComparison(t *testing.T) {
	const previousReason = `PREVIOUS_REASON_CANARY %q`
	const currentReason = `CURRENT_REASON_CANARY %q`
	a := programFixture(t, strings.Replace(previewProgram, "not allowed %q", previousReason, 1), "1")
	b := programFixture(t, strings.Replace(previewProgram, "not allowed %q", currentReason, 1), "2")
	f := verticalPreviewFlags{dir: []string{b.dir}, id: []string{b.id}, region: []string{b.region}, digest: []string{b.digest}, previousDir: []string{a.dir}, previousDigest: []string{a.digest}}
	current, previous, err := f.load()
	require.NoError(t, err)
	// Fresh sets allow every model; seed both revisions to exercise their denial messages.
	for _, pack := range []*profile.Pack{current, previous} {
		program, err := pack.Program()
		require.NoError(t, err)
		require.NoError(t, program.Add("allowed", "only"))
	}
	var out, stderr bytes.Buffer
	cmd := evaluateVerticalCmd()
	cmd.SetIn(strings.NewReader(`{"prompt":"abc"}`))
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	require.NoError(t, f.preview(cmd, current, previous))
	require.JSONEq(t, `{"denied":true,"reason_class":"policy_denial","finding_counts":{},"previous":{"denied":true,"reason_class":"policy_denial","finding_counts":{}},"decision_changed":true,"prompt_changed":false,"model_changed":false}`, out.String())
	require.Empty(t, stderr.String())
}
