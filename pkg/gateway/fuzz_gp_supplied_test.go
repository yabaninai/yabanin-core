package cli

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

func gpSuppliedMismatch(t *testing.T, text string) {
	t.Helper()
	root, other := t.TempDir(), t.TempDir()
	writeVersionedPack(t, root, "golden", "1", guardPackNoDBSample)
	writeVersionedPack(t, root, "alpha", "2", regexp.QuoteMeta(text))
	writeVersionedPack(t, other, "alpha", "2", regexp.QuoteMeta(text))
	writeVersionedPack(t, root, "alpha@beta", "2", regexp.QuoteMeta(text))
	pair := testPackSources(t, root, "golden", "alpha")
	foreign := testPackSources(t, other, "alpha")
	require.Equal(t, pair[1].Manifest, foreign[0].Manifest)
	pair[1].Manifest = append(pair[1].Manifest, '\n')

	for _, tc := range []struct {
		name    string
		root    string
		sources []guardhooks.PackSource
	}{
		{"missing root", "", testPackSources(t, root, "golden")},
		{"changed bytes", root, pair},
		{"different directory", root, foreign},
		{"ambiguous ID", root, testPackSources(t, root, "alpha@beta")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scriptedGuardStore{}
			life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny,
				tc.root, tc.sources, nil, config.GuardPackStartupDatabase)
			require.Empty(t, store.casCalls())
			require.Error(t, err)
			require.Nil(t, life)
		})
	}
}

func gpSuppliedLocal(t *testing.T, text string) {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "alpha@beta", "2", regexp.QuoteMeta(text))
	t.Setenv(guardPackNoDBStartupEnv, "env")
	life, err := ReconcileGuardPackLifecycle(t.Context(), nil, testLogger(), guardhooks.ModeDeny,
		"", testPackSources(t, root, "alpha@beta"), nil)
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "local supplied source", text, guardPackNoDBDecoy)
}
