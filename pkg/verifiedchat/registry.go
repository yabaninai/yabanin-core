package verifiedchat

import (
	"context"
	"errors"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
)

// Reader supplies current routing records from the primary database.
type Reader interface {
	VerifiedChat(context.Context, string, string) (adminstore.OrgCustomModel, error)
	ListOrgCustomModels(context.Context, string) ([]adminstore.OrgCustomModel, error)
	ChatAliases(context.Context, string) ([]adminstore.ModelAlias, error)
}

// Registry resolves only verified organization bindings.
type Registry struct {
	Store  Reader
	Config config.Gateway
}

type scopeKey struct{}

// WithScope binds the organization established by authentication.
func WithScope(ctx context.Context, org string) context.Context {
	return context.WithValue(ctx, scopeKey{}, org)
}

func scope(ctx context.Context) string {
	org, _ := ctx.Value(scopeKey{}).(string)
	return org
}

func canonical(aliases []adminstore.ModelAlias, name string) string {
	for _, a := range aliases {
		if a.Alias == name {
			return a.TargetModel
		}
	}
	return name
}

// Resolve marks failed lookups as unavailable for fallback executors.
func (r *Registry) Resolve(ctx context.Context, name string) resolver.ModelInfo {
	mi, err := r.ResolveChecked(ctx, name)
	if err != nil {
		return resolver.ModelInfo{ModelName: name, Fallback: true}
	}
	return mi
}

// ResolveChecked preserves registry failures for terminal policy decisions.
func (r *Registry) ResolveChecked(ctx context.Context, name string) (resolver.ModelInfo, error) {
	org := scope(ctx)
	miss := resolver.ModelInfo{ModelName: name, Fallback: true}
	if org == "" || !ValidName(name) {
		return miss, nil
	}
	aliases, err := r.Store.ChatAliases(ctx, org)
	if err != nil {
		return resolver.ModelInfo{}, err
	}
	target := canonical(aliases, name)
	row, err := r.Store.VerifiedChat(ctx, org, target)
	if err != nil {
		return resolver.ModelInfo{}, err
	}
	if !r.valid(row, org, target) || row.UpstreamAPIKey == "" {
		return miss, nil
	}
	mi := resolver.ModelInfo{ModelName: row.ModelName, DisplayName: row.DisplayName, Provider: row.Provider,
		Tier: row.Tier, Region: row.Region, Enabled: true, VerifiedRevision: row.KeyVersion, VerifiedOrgID: org,
		UpstreamURL: row.UpstreamURL, UpstreamAPIKey: row.UpstreamAPIKey}
	if name != target {
		mi.Alias = name
	}
	return mi, nil
}

func (r *Registry) valid(row adminstore.OrgCustomModel, org, name string) bool {
	return row.OrgID == org && row.ModelName == name && row.Enabled && row.KeyVersion > 0 &&
		Allowed(r.Config, row.Provider, row.UpstreamURL)
}

// Check re-reads the binding at the final admission and on every attempt.
// No stale key, resolver substitution or changed alias is eligible.
func (r *Registry) Check(ctx context.Context, org string, mi resolver.ModelInfo) (bool, error) {
	if org == "" || org != scope(ctx) || mi.VerifiedOrgID != org || mi.VerifiedRevision == 0 || mi.Fallback {
		return false, nil
	}
	name := mi.ModelName
	if mi.Alias != "" {
		name = mi.Alias
	}
	fresh, err := r.ResolveChecked(ctx, name)
	if err != nil {
		return false, err
	}
	return sameRoute(fresh, mi), nil
}

func sameRoute(a, b resolver.ModelInfo) bool {
	return a.Enabled && b.Enabled && a.ModelName == b.ModelName &&
		a.Provider == b.Provider && a.UpstreamURL == b.UpstreamURL && a.Region == b.Region &&
		a.UpstreamAPIKey == b.UpstreamAPIKey && a.VerifiedRevision == b.VerifiedRevision
}

// Visible represents one canonical model or an exact alias in the client catalog.
type Visible struct {
	adminstore.OrgCustomModel
	Alias string
}

// List uses the redacted rows. Listing a model never decrypts a key.
func (r *Registry) List(ctx context.Context) ([]Visible, error) {
	org := scope(ctx)
	if org == "" {
		return nil, errors.New("verified model listing requires an organization")
	}
	models, err := r.Store.ListOrgCustomModels(ctx, org)
	if err != nil {
		return nil, err
	}
	aliases, err := r.Store.ChatAliases(ctx, org)
	if err != nil {
		return nil, err
	}
	return r.visible(models, aliases, org), nil
}
func (r *Registry) visible(models []adminstore.OrgCustomModel, aliases []adminstore.ModelAlias, org string) []Visible {
	available := make(map[string]adminstore.OrgCustomModel)
	var visible []Visible
	for _, m := range models {
		if m.ChatVerifiedAt == nil || !r.valid(m, org, m.ModelName) {
			continue
		}
		available[m.ModelName] = m
		visible = append(visible, Visible{OrgCustomModel: m})
	}
	for _, a := range aliases {
		if m, ok := available[a.TargetModel]; ok && a.Alias != a.TargetModel && ValidName(a.Alias) {
			visible = append(visible, Visible{OrgCustomModel: m, Alias: a.Alias})
		}
	}
	return visible
}
