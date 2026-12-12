package adminstore

import (
	"context"
	"fmt"
)

// routed for one organization: the (global) model registry entries with their
// failover chains and tier pools, the model aliases with their targets, the
// org's routing rules with their targets, and the warnings computed over
// those targets (chain/cycle/disabled-target classes). Nothing here writes.

// RoutingMapModel is one models_registry row as the map view needs it.
// Upstream URL and API key are deliberately excluded — the map is visible to
// org members and must never carry upstream credentials.
type RoutingMapModel struct {
	ModelName      string   `json:"model_name"`
	DisplayName    string   `json:"display_name"`
	Tier           string   `json:"tier"`
	Provider       string   `json:"provider"`
	Enabled        bool     `json:"enabled"`
	FallbackModel  *string  `json:"fallback_model,omitempty"`
	FailoverModels []string `json:"failover_models"`
	TierPool       []string `json:"tier_pool"`
}

// RoutingMapAlias is one alias → target edge.
type RoutingMapAlias struct {
	Alias       string `json:"alias"`
	TargetModel string `json:"target_model"`
}

// RoutingMapRule is one org routing rule → target edge.
type RoutingMapRule struct {
	ID          string `json:"id"`
	MatchExpr   string `json:"match_expr"`
	TargetModel string `json:"target_model"`
	Priority    int    `json:"priority"`
	Enabled     bool   `json:"enabled"`
}

// RoutingMapWarning is one computed configuration problem. Code is a stable
// machine-readable identifier (the UI keys on it); Scope says which section
// of the map the warning belongs to.
type RoutingMapWarning struct {
	Code    string `json:"code"`  // chain_target_missing | chain_target_disabled | chain_cycle | alias_target_missing | alias_target_disabled | rule_target_missing | rule_target_disabled | rule_overlap
	Scope   string `json:"scope"` // model | alias | rule
	Source  string `json:"source"`
	Target  string `json:"target,omitempty"`
	Message string `json:"message"`
	// PeerCount is set for rule_overlap only: how many other ENABLED rules
	// share the source rule's match expression. It is a count, never a list,
	// so a group of k rules costs k bounded warnings rather than k²; and it
	// describes peer RULES, so it never rides Target, which names a model.
	PeerCount int `json:"peer_count,omitempty"`
}

// RoutingMap is the full read-only routing view for one organization.
// Models and aliases are platform-global; rules are org-scoped. Slices are
// always non-nil so an empty view serializes as [] (honest empty), not null.
type RoutingMap struct {
	OrgID    string              `json:"org_id"`
	Models   []RoutingMapModel   `json:"models"`
	Aliases  []RoutingMapAlias   `json:"aliases"`
	Rules    []RoutingMapRule    `json:"rules"`
	Warnings []RoutingMapWarning `json:"warnings"`
}

// Warning codes emitted by computeRoutingWarnings.
const (
	WarnChainTargetMissing  = "chain_target_missing"
	WarnChainTargetDisabled = "chain_target_disabled"
	WarnChainCycle          = "chain_cycle"
	WarnAliasTargetMissing  = "alias_target_missing"
	WarnAliasTargetDisabled = "alias_target_disabled"
	WarnRuleTargetMissing   = "rule_target_missing"
	WarnRuleTargetDisabled  = "rule_target_disabled"
	WarnRuleOverlap         = "rule_overlap"
)

// GetRoutingMap assembles the routing map for orgID: every registry model,
// every alias, the org's rules, and the warnings computed over the target
// references. Models/aliases are global platform configuration; only the
// rules section is scoped to orgID.
func (s *Store) GetRoutingMap(ctx context.Context, orgID string) (*RoutingMap, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}

	rows, err := s.db.Query(ctx, `
		SELECT model_name, display_name, tier, provider, enabled,
		       fallback_model, failover_models, tier_pool
		FROM models_registry
		ORDER BY model_name`)
	if err != nil {
		return nil, fmt.Errorf("routing map models: %w", err)
	}
	models := []RoutingMapModel{}
	for rows.Next() {
		var m RoutingMapModel
		m.FailoverModels = []string{}
		m.TierPool = []string{}
		if err := rows.Scan(&m.ModelName, &m.DisplayName, &m.Tier, &m.Provider, &m.Enabled,
			&m.FallbackModel, &m.FailoverModels, &m.TierPool); err != nil {
			return nil, fmt.Errorf("scan routing map model: %w", err)
		}
		models = append(models, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("routing map models: %w", err)
	}

	aliases, err := s.ListModelAliases(ctx)
	if err != nil {
		return nil, fmt.Errorf("routing map aliases: %w", err)
	}
	aliasRows := make([]RoutingMapAlias, 0, len(aliases))
	for _, a := range aliases {
		aliasRows = append(aliasRows, RoutingMapAlias{Alias: a.Alias, TargetModel: a.TargetModel})
	}

	ruleRows, err := s.db.Query(ctx, `
		SELECT id::text, match_expr, target_model, priority, enabled
		FROM routing_rules
		WHERE org_id = $1
		ORDER BY priority, created_at, id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("routing map rules: %w", err)
	}
	rules := []RoutingMapRule{}
	for ruleRows.Next() {
		var r RoutingMapRule
		if err := ruleRows.Scan(&r.ID, &r.MatchExpr, &r.TargetModel, &r.Priority, &r.Enabled); err != nil {
			return nil, fmt.Errorf("scan routing map rule: %w", err)
		}
		rules = append(rules, r)
	}
	if err := ruleRows.Err(); err != nil {
		return nil, fmt.Errorf("routing map rules: %w", err)
	}

	return &RoutingMap{
		OrgID:    orgID,
		Models:   models,
		Aliases:  aliasRows,
		Rules:    rules,
		Warnings: computeRoutingWarnings(models, aliasRows, rules),
	}, nil
}

// computeRoutingWarnings derives the configuration warnings for a routing
// map. It is a pure function so the rules stay unit-testable without a DB:
//
//   - a failover/fallback chain entry that names a nonexistent or disabled
//     model (chain_target_missing / chain_target_disabled);
//   - a chain that loops back on itself (chain_cycle) — the gateway skips
//     such entries when building the attempt chain, so the map must say why
//     a listed hop never runs;
//   - an alias that resolves to a nonexistent or disabled model;
//   - an ENABLED rule whose target is a nonexistent or disabled model
//     (disabled rules are inert, so their targets are not warned about);
//   - an ENABLED rule whose match expression is byte-identical to another
//     ENABLED rule's (rule_overlap): at most one of them ever routes a
//     request, so the map flags the whole group without ranking it.
//
// The per-section bodies live in the chainWarnings/aliasWarnings/
// ruleTargetWarnings/ruleOverlapWarnings helpers.
func computeRoutingWarnings(models []RoutingMapModel, aliases []RoutingMapAlias, rules []RoutingMapRule) []RoutingMapWarning {
	byName := make(map[string]*RoutingMapModel, len(models))
	for i := range models {
		byName[models[i].ModelName] = &models[i]
	}
	status := func(name string) string {
		m, ok := byName[name]
		if !ok {
			return "missing"
		}
		if !m.Enabled {
			return "disabled"
		}
		return "ok"
	}

	warnings := []RoutingMapWarning{}
	warnings = append(warnings, chainWarnings(models, status)...)
	warnings = append(warnings, aliasWarnings(aliases, status)...)
	warnings = append(warnings, ruleTargetWarnings(rules, status)...)
	warnings = append(warnings, ruleOverlapWarnings(rules)...)
	return warnings
}

// chainWarnings reports failover/fallback chain problems per model: hops
// that loop back on themselves and hops that name a missing or disabled
// model.
func chainWarnings(models []RoutingMapModel, status func(string) string) []RoutingMapWarning {
	warnings := []RoutingMapWarning{}
	for i := range models {
		m := &models[i]
		// The chain the gateway assembles is [self] + fallback_model +
		// failover_models (pkg/router buildChain skips entries it has
		// already seen — that skip is exactly the cycle case).
		seen := map[string]bool{m.ModelName: true}
		for _, t := range chainTargets(m) {
			if t == "" {
				continue
			}
			if w, ok := chainHopWarning(m, t, seen[t], status(t)); ok {
				warnings = append(warnings, w)
			}
			seen[t] = true
		}
	}
	return warnings
}

// chainTargets lists the hops the gateway would try after the model
// itself: the fallback model first, then the failover models.
func chainTargets(m *RoutingMapModel) []string {
	targets := make([]string, 0, len(m.FailoverModels)+1)
	if m.FallbackModel != nil && *m.FallbackModel != "" {
		targets = append(targets, *m.FallbackModel)
	}
	return append(targets, m.FailoverModels...)
}

// chainHopWarning diagnoses one chain hop: either it loops back on a hop
// the gateway already tried (the cycle case), or it names a missing or
// disabled model. ok=false means the hop is healthy.
func chainHopWarning(m *RoutingMapModel, t string, loop bool, st string) (RoutingMapWarning, bool) {
	if loop {
		return RoutingMapWarning{
			Code: WarnChainCycle, Scope: "model", Source: m.ModelName, Target: t,
			Message: fmt.Sprintf("failover chain of %q loops back to %q; the gateway skips repeated hops", m.ModelName, t),
		}, true
	}
	return chainTargetWarning(m, t, st)
}

// chainTargetWarning describes one chain hop that points at a missing or
// disabled model; ok=false means the hop is healthy.
func chainTargetWarning(m *RoutingMapModel, t, st string) (RoutingMapWarning, bool) {
	switch st {
	case "missing":
		return RoutingMapWarning{
			Code: WarnChainTargetMissing, Scope: "model", Source: m.ModelName, Target: t,
			Message: fmt.Sprintf("failover chain of %q points at nonexistent model %q", m.ModelName, t),
		}, true
	case "disabled":
		return RoutingMapWarning{
			Code: WarnChainTargetDisabled, Scope: "model", Source: m.ModelName, Target: t,
			Message: fmt.Sprintf("failover chain of %q points at disabled model %q", m.ModelName, t),
		}, true
	}
	return RoutingMapWarning{}, false
}

// aliasWarnings reports aliases that resolve to a missing or disabled model.
func aliasWarnings(aliases []RoutingMapAlias, status func(string) string) []RoutingMapWarning {
	warnings := []RoutingMapWarning{}
	for _, a := range aliases {
		switch status(a.TargetModel) {
		case "missing":
			warnings = append(warnings, RoutingMapWarning{
				Code: WarnAliasTargetMissing, Scope: "alias", Source: a.Alias, Target: a.TargetModel,
				Message: fmt.Sprintf("alias %q points at nonexistent model %q", a.Alias, a.TargetModel),
			})
		case "disabled":
			warnings = append(warnings, RoutingMapWarning{
				Code: WarnAliasTargetDisabled, Scope: "alias", Source: a.Alias, Target: a.TargetModel,
				Message: fmt.Sprintf("alias %q points at disabled model %q", a.Alias, a.TargetModel),
			})
		}
	}
	return warnings
}

// ruleTargetWarnings reports ENABLED rules whose target is a missing or
// disabled model (disabled rules are inert, so their targets stay quiet).
func ruleTargetWarnings(rules []RoutingMapRule, status func(string) string) []RoutingMapWarning {
	warnings := []RoutingMapWarning{}
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		switch status(r.TargetModel) {
		case "missing":
			warnings = append(warnings, RoutingMapWarning{
				Code: WarnRuleTargetMissing, Scope: "rule", Source: r.ID, Target: r.TargetModel,
				Message: fmt.Sprintf("routing rule %q targets nonexistent model %q", r.ID, r.TargetModel),
			})
		case "disabled":
			warnings = append(warnings, RoutingMapWarning{
				Code: WarnRuleTargetDisabled, Scope: "rule", Source: r.ID, Target: r.TargetModel,
				Message: fmt.Sprintf("routing rule %q targets disabled model %q", r.ID, r.TargetModel),
			})
		}
	}
	return warnings
}

// ruleOverlapWarnings flags every ENABLED rule whose match expression is
// byte-identical to another ENABLED rule's. The engine evaluates rules
// highest-priority first and stops at the first match, so at most one rule
// of such a group ever routes a request — which one depends on priority
// and, for equal priorities, on database order this map cannot see. The
// warning therefore reports the size of the group and ranks nothing; the
// rows arrive in map order (priority ascending), which is NOT the
// evaluation order. Disabled twins are inert and stay quiet.
func ruleOverlapWarnings(rules []RoutingMapRule) []RoutingMapWarning {
	sizes := make(map[string]int, len(rules))
	for _, r := range rules {
		if r.Enabled {
			sizes[r.MatchExpr]++
		}
	}
	warnings := []RoutingMapWarning{}
	for _, r := range rules {
		peers := sizes[r.MatchExpr] - 1
		if !r.Enabled || peers < 1 {
			continue
		}
		warnings = append(warnings, overlapWarning(r.ID, peers))
	}
	return warnings
}

// overlapWarning describes one member of an overlapping group: peers is the
// number of OTHER enabled rules sharing its match expression. The message
// has the same shape for every member, so nothing ranks them.
func overlapWarning(id string, peers int) RoutingMapWarning {
	return RoutingMapWarning{
		Code: WarnRuleOverlap, Scope: "rule", Source: id, PeerCount: peers,
		Message: fmt.Sprintf("routing rule %q shares its match expression with other enabled rules (peer_count: %d); the engine evaluates rules highest-priority first and stops at the first match, so at most one of them routes any request", id, peers),
	}
}
