package cli

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const (
	guardPackNoDBStartupEnv = "YABANIN_GUARD_PACK_STARTUP"
	guardPackNoDBSample     = "LOCAL_STARTUP_SAMPLE"
	guardPackNoDBDecoy      = "LOCAL_STARTUP_DECOY"
)

func setGuardPackNoDBFixture(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "^"+guardPackNoDBSample+"$")
	writeVersionedPack(t, root, "decoy", "1", "^"+guardPackNoDBDecoy+"$")
	signedWiringEnv(t, root, "")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
}

func TestGuardPackStartupPolicyNoDBUsesEnvPack(t *testing.T) {
	setGuardPackNoDBFixture(t)
	for _, tc := range []struct {
		name  string
		value string
		unset bool
	}{
		{name: "unset", unset: true},
		{name: "blank", value: ""},
		{name: "database", value: "database"},
		{name: "env", value: "env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(guardPackNoDBStartupEnv, tc.value)
			if tc.unset {
				require.NoError(t, os.Unsetenv(guardPackNoDBStartupEnv))
			}

			w := &gatewayWiring{l: testLogger()}
			w.cfg.GuardMode = "deny"
			gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
			require.NoError(t, loadGuardHooks(t.Context(), w, gw))
			require.NotNil(t, gw.guardHooks)
			require.Nil(t, gw.guardWatch)

			out, err := gw.applyEgressGuards([]byte(guardPackNoDBSample))
			require.ErrorIs(t, err, guardhooks.ErrDenied)
			require.Nil(t, out)
			out, err = gw.applyEgressGuards([]byte(guardPackNoDBDecoy))
			require.NoError(t, err)
			require.Equal(t, guardPackNoDBDecoy, string(out))
		})
	}
}

func TestGuardPackStartupPolicyNoDBRefusesInvalidMode(t *testing.T) {
	setGuardPackNoDBFixture(t)
	const invalid = "unsupported-startup-mode-marker"
	t.Setenv(guardPackNoDBStartupEnv, invalid)

	var logs bytes.Buffer
	w := &gatewayWiring{l: slog.New(slog.NewTextHandler(&logs, nil))}
	w.cfg.GuardMode = "deny"
	gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
	err := loadGuardHooks(t.Context(), w, gw)
	require.Error(t, err)
	if strings.Contains(err.Error(), invalid) {
		t.Fatal("startup refusal echoed the invalid mode in the error")
	}
	require.ErrorContains(t, err, "startup refused")
	require.Nil(t, gw.guardWatch)
	require.Nil(t, gw.guardLifecycle)
	require.Nil(t, gw.guardHooks, "refused startup must not publish a lifecycle hook")
	if strings.Contains(logs.String(), invalid) {
		t.Fatal("startup refusal echoed the invalid mode in the logs")
	}
}
