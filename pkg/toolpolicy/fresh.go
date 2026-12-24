package toolpolicy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
)

// FreshDecision is an explicit authorization verdict for one concrete call.
// Revision identifies the matching enabled rows, including non-winning rules.
// An unavailable or unevaluatable policy never returns Allowed.
type FreshDecision struct {
	Allowed        bool
	Revision       string
	CredentialMode string
	snapshot       *cachedPolicies
	subject        string
	server         string
	tool           string
}

// DecideFresh evaluates an explicit policy and its args rules without reading
// or populating the cache. A missing match or any error denies.
func (e *Engine) DecideFresh(ctx context.Context, orgID, subject, server, tool string, args json.RawMessage) (FreshDecision, error) {
	if e == nil || e.loader == nil {
		return FreshDecision{}, errors.New("toolpolicy: fresh decision requires a loader")
	}
	return e.decideFresh(ctx, e.loader.ListEnabled, orgID, subject, server, tool, args)
}

// DecideFreshInTx evaluates policy in the caller's transaction. It refuses
// loaders that cannot read the supplied snapshot; it never falls back.
func (e *Engine) DecideFreshInTx(ctx context.Context, tx pgx.Tx, orgID, subject, server, tool string, args json.RawMessage) (FreshDecision, error) {
	if e == nil {
		return FreshDecision{}, errors.New("toolpolicy: fresh decision requires an engine")
	}
	loader, ok := e.loader.(interface {
		ListEnabledInTx(context.Context, pgx.Tx, string) ([]Policy, error)
	})
	if !ok || tx == nil {
		return FreshDecision{}, errors.New("toolpolicy: fresh decision requires a snapshot loader")
	}
	return e.decideFresh(ctx, func(ctx context.Context, org string) ([]Policy, error) {
		return loader.ListEnabledInTx(ctx, tx, org)
	}, orgID, subject, server, tool, args)
}

func (e *Engine) decideFresh(ctx context.Context, load func(context.Context, string) ([]Policy, error), orgID, subject, server, tool string, args json.RawMessage) (FreshDecision, error) {
	if err := ctx.Err(); err != nil {
		return FreshDecision{}, err
	}
	if !hasConcreteScope(orgID, subject, server, tool) {
		return FreshDecision{}, errors.New("toolpolicy: fresh decision requires a loader and concrete call scope")
	}
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	value, err := decodeFreshArgs(args)
	if err != nil {
		return FreshDecision{}, err
	}
	rows, err := load(ctx, orgID)
	if err != nil {
		return FreshDecision{}, err
	}
	snapshot, err := compileMatching(rows, orgID, subject, server, tool)
	if err != nil || len(snapshot.policies) == 0 {
		return FreshDecision{}, err
	}
	d, err := e.evaluateFresh(snapshot, subject, server, tool, args, value)
	if ctx.Err() != nil {
		return FreshDecision{}, ctx.Err()
	}
	return d, err
}

func hasConcreteScope(orgID, subject, server, tool string) bool {
	return orgID != "" && subject != "" && server != "" && tool != ""
}

func matchesCall(p Policy, subject, server, tool string) bool {
	return p.Enabled && (p.Subject == "*" || p.Subject == subject) && matches(p.Server, server) && matches(p.Tool, tool)
}

func compileMatching(rows []Policy, orgID, subject, server, tool string) (*cachedPolicies, error) {
	snapshot := &cachedPolicies{}
	for _, p := range rows {
		if p.Server == "" {
			p.Server = "*"
		}
		if !matchesCall(p, subject, server, tool) {
			continue
		}
		if p.OrgID != orgID || ValidateAction(p.Action) != nil {
			return nil, errors.New("toolpolicy: invalid matching policy")
		}
		p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
		p.Rules = slices.Clone(p.Rules)
		snapshot.policies = append(snapshot.policies, p)
	}
	slices.SortFunc(snapshot.policies, func(a, b Policy) int { return cmp.Compare(a.Name, b.Name) })
	snapshot.compiled = make([]compiledRules, len(snapshot.policies))
	for i, p := range snapshot.policies {
		if i > 0 && p.Name == snapshot.policies[i-1].Name {
			return nil, errors.New("toolpolicy: ambiguous matching policy names")
		}
		rules, err := CompileRules(p.Rules)
		if err != nil {
			return nil, errors.New("toolpolicy: invalid matching policy rules")
		}
		snapshot.compiled[i] = compiledRules{rules: rules}
	}
	return snapshot, nil
}

func (e *Engine) evaluateFresh(snapshot *cachedPolicies, subject, server, tool string, args json.RawMessage, value any) (FreshDecision, error) {
	encoded, err := json.Marshal(snapshot.policies)
	if err != nil {
		return FreshDecision{}, errors.New("toolpolicy: cannot encode matching policies")
	}
	sum := sha256.Sum256(encoded)
	d := FreshDecision{
		Revision: "toolpolicy-v1:" + hex.EncodeToString(sum[:]), snapshot: snapshot,
		subject: subject, server: server, tool: tool,
		Allowed: e.decideWinner(snapshot, subject, server, tool).Action == ActionAllow,
	}
	var modePolicy *Policy
	for i := range snapshot.policies {
		p, rules := &snapshot.policies[i], snapshot.compiled[i].rules
		if mode := rules.CredentialMode(); mode != "" && betterThan(p, modePolicy, subject, server, tool) {
			d.CredentialMode, modePolicy = mode, p
		}
	}
	d.Allowed = d.allowsDecodedArgs(args, value)
	return d, nil
}

// AllowsArgs applies the snapshot's rules to an additional representation of
// the same call, such as the exact encoded arguments that will be sent.
func (d FreshDecision) AllowsArgs(args json.RawMessage) bool {
	value, err := decodeFreshArgs(args)
	return err == nil && d.allowsDecodedArgs(args, value)
}

func (d FreshDecision) allowsDecodedArgs(args json.RawMessage, value any) bool {
	if !d.Allowed || d.snapshot == nil {
		return false
	}
	for _, cr := range d.snapshot.compiled {
		if cr.rules.checkArgs(args, value, nil).Denied {
			return false
		}
	}
	return true
}

// GuardResult applies the same policy snapshot used to authorize the call.
func (d FreshDecision) GuardResult(result json.RawMessage) ResultReport {
	if !d.Allowed || d.snapshot == nil {
		return ResultReport{Action: ResultDeny, Reason: "tool call was not authorized"}
	}
	return guardResult(d.snapshot, d.subject, d.server, d.tool, result)
}
