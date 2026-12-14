//go:build integration

package migrate

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

// TestRun_RegionalModelExplicitSetup: a fresh stand ships no regional
// example rows and the sovereign list stays empty; once the sovereign facts
// are recorded for regional models (here by SQL, because the admin Create
// request carries none of them), the list shows exactly those, and the
// regional adapters stay admitted by the catalog constraint and by the
// Add-model path.
func TestRun_RegionalModelExplicitSetup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	connStr, ownerPool, _ := spinBaselineStand(t, ctx)

	_, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "fresh-DB baseline apply must succeed")
	store := adminstore.New(ownerPool, slog.Default(), nil)

	sovereign, err := store.ListSovereignModels(ctx)
	require.NoError(t, err)
	require.Empty(t, sovereign, "a fresh install must not list regional example models")
	rows, total, err := store.ListModels(ctx, adminstore.NewPageFilter(1, 100))
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Equal(t, int64(0), total)

	// The operator registers regional models with their availability facts:
	// open weights without a hosted API stay disabled, a public API is
	// wired with its endpoint.
	for _, m := range []struct {
		name, upstream, country, tier, weights string
		enabled                                bool
	}{
		{"taide-large", "", "SA", "open_weights", "https://huggingface.co/tiiuae/taide-32b", false},
		{"fpt-llm-45b", "https://api.fpt.ai/llm", "VN", "full", "", true},
	} {
		// vendor_hq is set because the sovereign list reads it into a
		// non-nullable string (a NULL there fails that read path).
		_, err := ownerPool.Exec(ctx, `
			INSERT INTO models_registry
				(model_name, display_name, tier, provider, upstream_url, enabled,
				 country, jurisdiction, sovereignty_tier, vendor_hq, weights_url)
			VALUES ($1, $1, 'smart', 'custom', NULLIF($2, ''), $3, $4, $4, $5, $4, NULLIF($6, ''))`,
			m.name, m.upstream, m.enabled, m.country, m.tier, m.weights)
		require.NoError(t, err, "operator registration of %s must be admitted", m.name)
	}

	sovereign, err = store.ListSovereignModels(ctx)
	require.NoError(t, err)
	require.Equal(t, []adminstore.SovereignModel{
		{Name: "taide-large", Display: "taide-large", Tier: "smart", Provider: "custom",
			Country: "SA", Juris: "SA", SoTier: "open_weights", VendorHQ: "SA"},
		{Name: "fpt-llm-45b", Display: "fpt-llm-45b", Tier: "smart", Provider: "custom",
			Country: "VN", Juris: "VN", SoTier: "full", VendorHQ: "VN", Enabled: true},
	}, sovereign, "the sovereign list must show exactly the operator's regional models")

	// The catalog constraint at head still admits every regional adapter.
	var chkProvider string
	require.NoError(t, ownerPool.QueryRow(ctx,
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'chk_provider'`).
		Scan(&chkProvider))
	for _, adapter := range append(slices.Clone(regionalVendorAdapters), "custom") {
		require.Contains(t, chkProvider, "'"+adapter+"'::text", "adapter %s must stay admitted at head", adapter)
	}

	// Add with a regional vendor adapter is the operator's explicit setup.
	upstream := "https://api.sakana.ai"
	_, err = store.CreateModelWithParams(ctx, adminstore.CreateModelParams{
		ModelName: "sakana-evo", DisplayName: "Sakana AI Evo", Tier: "smart",
		Provider: "sakana", UpstreamURL: &upstream,
	})
	require.NoError(t, err, "Add must still accept a regional vendor adapter")
	_, total, err = store.ListModels(ctx, adminstore.NewPageFilter(1, 100))
	require.NoError(t, err)
	require.Equal(t, int64(3), total, "the registry must hold exactly the operator's three models")
}
