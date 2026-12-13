package migrate

import (
	"errors"
	"testing"

	"github.com/golang-migrate/migrate/v4"
)

func TestDownNoopDecision(t *testing.T) {
	tests := []struct {
		name      string
		current   int64
		dirty     bool
		target    int
		wantNoop  bool
		wantDirty bool
	}{
		{name: "dirty at target refuses", current: 12, dirty: true, target: 12, wantDirty: true},
		{name: "dirty below target refuses", current: 12, dirty: true, target: 13, wantDirty: true},
		{name: "dirty above target refuses", current: 12, dirty: true, target: 11, wantDirty: true},
		{name: "clean at target is no-op", current: 12, target: 12, wantNoop: true},
		{name: "clean below target is no-op", current: 12, target: 13, wantNoop: true},
		{name: "empty ledger is no-op", target: 12, wantNoop: true},
		{name: "clean above target migrates", current: 12, target: 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			noop, err := downNoopDecision(tt.current, tt.dirty, tt.target)
			if tt.wantDirty {
				assertDirtyVersion(t, err, tt.current)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if noop != tt.wantNoop {
				t.Fatalf("no-op = %t, want %t", noop, tt.wantNoop)
			}
		})
	}
}

func assertDirtyVersion(t *testing.T, err error, current int64) {
	t.Helper()
	var dirtyErr migrate.ErrDirty
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("want typed ErrDirty, got %v", err)
	}
	if dirtyErr.Version != int(current) {
		t.Fatalf("ErrDirty version = %d, want %d", dirtyErr.Version, current)
	}
}
