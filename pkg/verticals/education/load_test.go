package education

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// writeRevision stores a profile revision inside the private fixture directory.
func writeRevision(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.WriteFile(name, data, 0o600))
}

func TestShippedEducationDefaults(t *testing.T) {
	require.Equal(t, ResidencyRule{
		AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"sovereign_us", "open_weights"},
		DataResidency: "US",
	}, DefaultRules())
}

func TestLoadPinnedEducationRevision(t *testing.T) {
	dir := t.TempDir()
	raw, err := os.ReadFile("../../../packs/verticals/education_ferpa.json")
	require.NoError(t, err)
	revision := strings.NewReplacer(`"pack_version": "1"`, `"pack_version": "2"`, `"student", "grade", "gpa"`, `"transcript"`).Replace(string(raw))
	writeRevision(t, dir, "education_ferpa.json", []byte(revision))
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte(revision)))
	pack, err := Load(dir, pin)
	require.NoError(t, err)
	require.NotNil(t, pack)
	require.Equal(t, pin, pack.Digest())

	in := verticals.Request{ModelRequested: "local", Prompt: "Review the Transcript"}
	_, out, err := pack.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, verticals.Response{Model: "local", Prompt: "Review the Transcript", Metadata: map[string]string{
		"ferpa_flagged": "true", "education_data_detected": "true",
	}}, out)
	in.Prompt = "Review the grade"
	_, out, err = pack.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, verticals.Response{Model: "local", Prompt: "Review the grade"}, out)

	got, err := Load(dir, fmt.Sprintf("%x", sha256.Sum256(raw)))
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.Nil(t, got)
}

func TestEducationRejectsPinnedProgramBeforeCompilation(t *testing.T) {
	const raw = `{
		"schema_version":"vertical.profile.v1","pack_id":"education_ferpa","pack_version":"2","region":"US",
		"name":"Program revision","description":"Program admission fixture",
		"defaults":{"allowed_jurisdictions":["US"],"allowed_model_families":["local"],"data_residency":"US","cross_border_allowed":false},
		"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1}},
			"evaluate":{"reason":"empty","checks":[]},"transform":{"metadata_init":"on_write","steps":[]},
			"report":{"encoding":"json_v1","fields":[{"name":"vertical","kind":"string","value":"fixture"}]}}
	}`
	for _, tc := range []struct {
		name, doc  string
		compilable bool
	}{
		{"compilable", raw, true},
		{"invalid program version", strings.Replace(raw, `"program":{"version":1`, `"program":{"version":2`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := []byte(tc.doc)
			writeRevision(t, dir, "education_ferpa.json", data)
			pin := fmt.Sprintf("%x", sha256.Sum256(data))
			_, err := profile.Load(dir, "education_ferpa", "US", pin)
			if tc.compilable {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, profile.ErrInvalid)
			}
			pack, err := Load(dir, pin)
			require.ErrorIs(t, err, profile.ErrInvalid)
			require.ErrorContains(t, err, "unsupported program in legacy adapter")
			require.Nil(t, pack)
		})
	}
}

func TestEducationNewFailsClosedWithoutShippedAsset(t *testing.T) {
	t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
	pack := New()
	require.Empty(t, pack.Digest())
	decision := pack.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "US"}, &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}})
	require.Equal(t, policy.Decision{PackID: "education_ferpa", Region: "US", Reason: "vertical pack unavailable"}, decision)
	_, out, err := pack.Transform(t.Context(), verticals.Request{Prompt: "ordinary question"})
	require.EqualError(t, err, "vertical pack unavailable")
	require.Equal(t, verticals.Response{Deny: true, DenyReason: "vertical pack unavailable"}, out)
}
