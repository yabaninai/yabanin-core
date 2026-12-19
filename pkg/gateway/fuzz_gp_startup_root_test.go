package cli

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/stretchr/testify/require"
)

func fuzzGpStartupRoot(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpStartupRootReadFailure, gpStartupRootExternal, gpStartupRootCore,
		gpStartupRootInvalidGateway, gpStartupRootInvalidReconcile)
}

func gpStartupRootReadFailure(t *testing.T, _ string) {
	t.Helper()
	down := errors.New("store unavailable")
	store := &scriptedGuardStore{readErr: down}
	err := checkGuardPackRoot(t.Context(), store, guardhooks.ModeDeny)
	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "read stored selection")
	require.NoError(t, checkGuardPackRoot(t.Context(), store, guardhooks.ModeOff))
	require.Empty(t, store.casCalls())
}

func gpStartupRootExternal(t *testing.T, _ string) {
	t.Helper()
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "external@1"}}
	err := checkGuardPackRoot(t.Context(), store, guardhooks.ModeDeny)
	require.ErrorContains(t, err, "YABANIN_GUARD_PACK_DIR is required for the stored guard pack")
	require.Empty(t, store.casCalls())
}

func gpStartupRootCore(t *testing.T, _ string) {
	t.Helper()
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "core"}}
	require.NoError(t, checkGuardPackRoot(t.Context(), store, guardhooks.ModeDeny))
	require.Empty(t, store.casCalls())
}

func gpStartupRootInvalidGateway(t *testing.T, text string) {
	t.Helper()
	setGuardPackNoDBFixture(t)
	t.Setenv(guardPackNoDBStartupEnv, text)
	var logs bytes.Buffer
	w := &gatewayWiring{l: slog.New(slog.NewTextHandler(&logs, nil))}
	w.cfg.GuardMode = "deny"
	gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
	err := loadGuardHooks(t.Context(), w, gw)
	require.ErrorContains(t, err, "startup refused")
	require.NotContains(t, err.Error(), text)
	require.NotContains(t, logs.String(), text)
	require.Nil(t, gw.guardHooks)
	require.Nil(t, gw.guardLifecycle)
	require.Nil(t, gw.guardWatch)
}

func gpStartupRootInvalidReconcile(t *testing.T, text string) {
	t.Helper()
	t.Setenv(guardPackNoDBStartupEnv, text)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	lifecycle, err := ReconcileGuardPackLifecycle(t.Context(), nil, logger, guardhooks.ModeDeny, "", nil, nil)
	require.EqualError(t, err, "YABANIN_GUARD_PACK_STARTUP must be database or env")
	require.NotContains(t, logs.String(), text)
	require.Nil(t, lifecycle)
}
