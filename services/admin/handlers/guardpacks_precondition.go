package handlers

import (
	"context"
	"errors"
	"strconv"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

type guardRevision struct {
	n        int64
	provided bool
}

func (v *guardRevision) UnmarshalJSON(data []byte) error {
	n, err := strconv.ParseInt(string(data), 10, 64)
	if err != nil || n < 0 {
		return errors.New("expected a nonnegative integer revision")
	}
	*v = guardRevision{n, true}
	return nil
}

type guardPackRollbackBody struct {
	ExpectedRevision guardRevision `json:"expected_revision"`
}

// WithReload configures the durable lifecycle reader before mounting the routes.
func (g *GuardPackHandlers) WithReload(load func(context.Context) (*guardhooks.PackLifecycle, error)) *GuardPackHandlers {
	g.reload = load
	return g
}

// The mutation lock covers this check, staging and the final durable CAS.
// A legacy request may refresh a stale replica but must not silently commit
// against a selection it never observed.
func (g *GuardPackHandlers) mutationLifecycle(ctx context.Context, expected guardRevision) (*guardhooks.PackLifecycle, error) {
	current := g.lifecycle.Load()
	if g.reload == nil {
		if expected.provided && current.Selection().Revision != expected.n {
			return nil, policystore.ErrGuardPackConflict
		}
		return current, nil
	}
	if g.policy == nil {
		return nil, errors.New("guard pack store unavailable")
	}
	state, err := g.policy.ActiveGuardPackState(ctx)
	if err != nil {
		return nil, err
	}
	selection := state.Selection()
	if expected.provided && expected.n != selection.Revision {
		return nil, policystore.ErrGuardPackConflict
	}
	if current.Selection() == selection {
		return current, nil
	}
	return g.refreshSelection(ctx, selection, expected.provided)
}

func (g *GuardPackHandlers) refreshSelection(ctx context.Context, want guardhooks.PackRevision, pinned bool) (*guardhooks.PackLifecycle, error) {
	fresh, err := g.reload(ctx)
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, errors.New("guard pack lifecycle unavailable")
	}
	g.lifecycle.Store(fresh)
	if !pinned || fresh.Selection() != want {
		return nil, policystore.ErrGuardPackConflict
	}
	return fresh, nil
}
