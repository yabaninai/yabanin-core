package adminstore

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/stretchr/testify/require"
)

func TestBuildPricingMetadataAcquiresCatalogPricerOnce(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	first, digest := catalogPricerFixture(t, "catalog-first", 0.11, now)
	second, _ := catalogPricerFixture(t, "catalog-second", 0.22, now)
	lookups := 0
	meta := pricingCitation(func() *pricing.FilePricer {
		lookups++
		if lookups == 1 {
			return first
		}
		return second
	})
	require.Equal(t, 1, lookups)
	require.Equal(t, "yabanin-catalog@catalog-first 2026-10-01 sha256:"+digest, meta.PricingAsOf)
	require.NotNil(t, meta.PricingCatalog)
	require.Equal(t, PricingCatalogInfo{Version: "catalog-first", GeneratedAt: "2026-10-01", Digest: digest}, *meta.PricingCatalog)
}

func catalogPricerFixture(t *testing.T, version string, amount float64, now time.Time) (*pricing.FilePricer, string) {
	t.Helper()
	catalog, err := pricing.SealCatalog(pricing.Catalog{
		SchemaVersion: pricing.RefSchemaVersion, Version: version, GeneratedAt: "2026-10-01",
		Source: "counted-citation-test", ReviewSLADays: 90,
		Models: []pricing.RefModel{{Provider: "provider-fixture", Model: "model-fixture", Currency: "USD",
			EffectiveFrom: "2026-09-01", VerifiedAt: "2026-09-30", Status: pricing.RefStatusActive,
			Sources: []pricing.RefSource{{Kind: pricing.RefSourceURL, Ref: "https://prices.example.test/model", VerifiedAt: "2026-09-30"}},
			Rates:   []pricing.RefRate{{Axis: pricing.AxisInput, Unit: pricing.RefUnitPer1MTokens, Amount: &amount}, {Axis: pricing.AxisOutput, Unit: pricing.RefUnitPer1MTokens, Amount: &amount}},
		}},
	})
	require.NoError(t, err)
	catalogJSON, err := json.Marshal(catalog)
	require.NoError(t, err)
	pack, err := pricing.BuildRefPack(catalogJSON, nil)
	require.NoError(t, err)
	packJSON, err := pricing.MarshalRefPack(pack)
	require.NoError(t, err)
	pricer, err := pricing.ServeCatalogFromPackAt(packJSON, now)
	require.NoError(t, err)
	return pricer, catalog.Digest
}
