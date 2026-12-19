package defense_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/defense"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

func TestDefenseHelperBindings(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(os.Getenv("YABANIN_VERTICAL_ASSETS"), ID+".json"))
	require.NoError(t, err)
	for _, tc := range []struct{ name, old, next, key, declaration, model string }{
		{"unused pool", `"pool"`, `"renamed_pool"`, `"state": {`, `"state": {"pool":{"kind":"string_set","empty":"allow"},`, "other"},
		{"unused screening matcher", `"screening"`, `"renamed_screening"`, `"matchers": {`, `"matchers": {"screening":{"kind":"substring","source":"prompt","collect":"all_rules","fold":"both","terms":["canary"],"type":"decoy","message":"decoy %q","code":0},`, "helper-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.ReplaceAll(string(raw), tc.old, tc.next)
			changed = strings.Replace(changed, tc.key, tc.declaration, 1)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, ID+".json"), []byte(changed), 0o600))
			pin := fmt.Sprintf("%x", sha256.Sum256([]byte(changed)))
			generic, err := profile.Load(dir, ID, RegionName, pin)
			require.NoError(t, err)
			program, err := generic.Program()
			require.NoError(t, err)
			require.NoError(t, program.Add("pool", "helper-only"))
			_, out, err := generic.Transform(t.Context(), verticals.Request{ModelRequested: tc.model, Prompt: "ITAR"})
			require.NoError(t, err)
			require.Equal(t, "1", out.Metadata["flagged_terms"])
			require.False(t, out.Deny)
			pack, err := defense.Load(dir, pin)
			require.Nil(t, pack)
			require.ErrorIs(t, err, profile.ErrInvalid)
		})
	}
}
