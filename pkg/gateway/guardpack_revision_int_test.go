package cli

import (
	"context"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestGuardPackRevisionRejectsSameVersionReplacement_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM guard_pack_state WHERE id = 1`); err != nil {
			t.Errorf("cleanup guard_pack_state: %v", err)
		}
	})
	cas := policystore.NewGuardPolicyCAS(pool)
	ctx := t.Context()
	root := t.TempDir()
	const (
		golden  = "REVISION_GOLDEN_VALUE"
		alpha   = "REVISION_ALPHA_VALUE"
		altered = "REVISION_ALTERED_VALUE"
	)
	writeVersionedPack(t, root, "golden", "1", golden)
	writeVersionedPack(t, root, "alpha", "2", alpha)
	lifecycle, err := reconcileForTest(t, cas, root, "golden")
	if err != nil || lifecycle == nil {
		t.Fatalf("bootstrap golden: lifecycle present = %t, err = %v", lifecycle != nil, err)
	}
	w := newGuardPackWatcher(cas, testLogger(), guardhooks.ModeDeny, root, nil, nil)
	w.probeOnce(ctx)
	assertGuardPackRevisionEffects(t, w.currentHook(), "initial probe", golden, alpha, altered)

	if _, err := stageAndActivate(t, lifecycle, root, "alpha"); err != nil {
		t.Fatalf("activate original alpha: %v", err)
	}
	assertGuardPackRevisionEffects(t, lifecycle.ActiveHook(), "activation", alpha, golden, altered)

	// The replacement loads on its own; only the durable revision should reject it.
	writeVersionedPack(t, root, "alpha", "2", altered)
	replacement, err := guardhooks.LoadPackHook(guardhooks.ModeDeny, testPackSources(t, root, "alpha"))
	if err != nil {
		t.Fatalf("load replacement fixture: %v", err)
	}
	assertGuardPackRevisionEffects(t, replacement, "replacement fixture", altered, golden, alpha)
	if _, err := reconcileForTest(t, cas, root, "alpha"); err == nil {
		t.Error("cold reconcile accepted replaced alpha@2")
	}
	w.probeOnce(ctx)
	assertGuardPackRevisionEffects(t, w.currentHook(), "probe with replacement", golden, alpha, altered)

	writeVersionedPack(t, root, "alpha", "2", alpha)
	w.probeOnce(ctx)
	assertGuardPackRevisionEffects(t, w.currentHook(), "probe after restoring alpha", alpha, golden, altered)
}

func assertGuardPackRevisionEffects(t *testing.T, hook *guardhooks.Hook, phase, denied string, allowed ...string) {
	t.Helper()
	if _, _, err := hook.Apply(denied); !isGuardDenied(err) {
		t.Errorf("%s: Apply(%q) = %v, want denial", phase, denied, err)
	}
	for _, input := range allowed {
		if _, _, err := hook.Apply(input); err != nil {
			t.Errorf("%s: Apply(%q) = %v, want allowed", phase, input, err)
		}
	}
}
