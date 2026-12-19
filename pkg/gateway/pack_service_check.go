package cli

import (
	"context"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

type packServicePlanner struct {
	resolve   func(context.Context, string, string) (resolver.ServiceBinding, error)
	admission packServiceAdmission
	prices    *pricing.UnitFilePricer
}

func (p packServicePlanner) prepare(ctx context.Context, decl profile.ServiceDecl, input verticals.Request, parent budget.Request) (*preparedPackServiceRequest, packServiceHopPlan, error) {
	ctx, cancel, binding, err := p.resolveCheck(ctx, parent.OrgID, decl)
	if err != nil {
		return nil, packServiceHopPlan{}, err
	}
	// The permit retains the absolute deadline after this preflight context ends.
	defer cancel()
	schemas, err := profile.CompileServiceSchemas(decl)
	if err != nil {
		return nil, packServiceHopPlan{}, err
	}
	sealed, err := schemas.ProjectInput(decl, input, binding.RequestByteCap)
	if err != nil {
		return nil, packServiceHopPlan{}, err
	}
	prepared, err := preparePackServiceRequest(binding, sealed)
	if err != nil {
		return nil, packServiceHopPlan{}, err
	}
	plan, err := planPackServiceHop(ctx, p.admission, p.prices, prepared.binding, decl, prepared.body, parent)
	if err != nil {
		return nil, packServiceHopPlan{}, err
	}
	return prepared, plan, nil
}

func (p packServicePlanner) resolveCheck(parent context.Context, org string, decl profile.ServiceDecl) (context.Context, context.CancelFunc, resolver.ServiceBinding, error) {
	started := time.Now()
	if p.resolve == nil {
		return nil, nil, resolver.ServiceBinding{}, errPackServiceBinding
	}
	ctx, cancel := context.WithDeadline(parent, started.Add(decl.Deadline))
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, nil, resolver.ServiceBinding{}, err
	}
	binding, err := p.resolve(ctx, org, decl.ID)
	if err != nil {
		cancel()
		return nil, nil, resolver.ServiceBinding{}, err
	}
	// A tighter binding limit still measures from before resolution.
	bounded, cancelBounded := context.WithDeadline(ctx, started.Add(binding.Deadline))
	stop := func() { cancelBounded(); cancel() }
	if err := bounded.Err(); err != nil {
		stop()
		return nil, nil, resolver.ServiceBinding{}, err
	}
	return bounded, stop, binding, nil
}
