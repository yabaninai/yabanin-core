package adminstore

// Database-gated round trip for one emission evaluation through the
// component writer: skipped in -short like the other integration stands,
// so it is never part of the offline unit run.

import (
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/stretchr/testify/require"
)

// emissionEventTime is the instant of every component of the round trip
// and the date the evaluation selects its factor on (2025-06-15 UTC).
var emissionEventTime = time.Date(2025, time.June, 15, 12, 0, 0, 0, time.UTC)

func shippedEmissionsDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../../../packs/emissions")
	require.NoError(t, err)
	return dir
}

// emissionComponent shapes one evaluation into a delivered observation of
// the emissions meter: a measured factor is exact, a modeled one estimated
// with its range, and an unknown result carries no quantity. The factor
// citation travels in factor_version and the pack digest in formula.
func emissionComponent(t *testing.T, q dimensions.EmissionQuery, packDigest string, r dimensions.EmissionResult, id string) dimensions.Component {
	t.Helper()
	c := dimensions.Component{
		ComponentID: id, EventID: "evt-" + id, RequestID: "req-emissions",
		TenantID: "tenant-frozen",
		Meter:    "emissions.operational", Unit: r.Unit,
		SourceKind: "emission_factor", SourceRef: q.Region + "/" + q.Provider + "/" + q.Unit,
		Method: "emission-factor@1", Formula: packDigest,
		EventTime: emissionEventTime, EffectiveTime: emissionEventTime,
		Boundary: dimensions.BoundaryAllocation, Lifecycle: dimensions.LifecycleProvisional,
	}
	if r.FactorID != "" {
		c.SourceRef = r.FactorID
		c.FactorVersion = strconv.FormatInt(int64(r.Version), 10)
	}
	switch r.Uncertainty {
	case dimensions.UncertaintyMeasured:
		c.Precision, c.Quantity = dimensions.PrecisionExact, r.Quantity
	case dimensions.UncertaintyModeled:
		c.Precision, c.Quantity, c.Bounds = dimensions.PrecisionEstimated, r.Quantity, r.Bounds
	case dimensions.UncertaintyUnknown:
		c.Precision = dimensions.PrecisionUnknown
	}
	return c
}

// TestDimensionalEmissions_ResultRoundTripsThroughTheComponentWriter_Integration:
// a modeled result keeps its exact decimal, its range and its factor
// citation through the writer, and a result with no factor is stored as an
// unknown quantity — NULL, never the text 0.
func TestDimensionalEmissions_ResultRoundTripsThroughTheComponentWriter_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	org, _ := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"

	t.Setenv("YABANIN_EMISSION_ASSETS", shippedEmissionsDir(t))
	pack, err := dimensions.LoadShippedEmissionPack("", "")
	require.NoError(t, err)
	kwh, err := dimensions.ParseDecimal("3.5")
	require.NoError(t, err)
	present := dimensions.EmissionQuery{Region: "EU", Provider: "grid", Unit: "kWh", At: emissionEventTime}
	modeled, err := pack.Evaluate(present, kwh)
	require.NoError(t, err)
	require.Equal(t, "0.966", modeled.Quantity.String())
	require.Equal(t, "synthetic.grid.energy", modeled.FactorID)
	require.Equal(t, "0.7", modeled.Bounds.Lower.String())
	require.Equal(t, "1.4", modeled.Bounds.Upper.String())
	absent := dimensions.EmissionQuery{Region: "ZZ", Provider: "grid", Unit: "kWh", At: emissionEventTime}
	unknown, err := pack.Evaluate(absent, kwh)
	require.NoError(t, err)
	require.Nil(t, unknown.Quantity, "a missing factor is unknown, never zero")

	digest := pack.Pin().Digest
	batch := []dimensions.Component{
		emissionComponent(t, present, digest, modeled, "comp-emissions-modeled"),
		emissionComponent(t, absent, digest, unknown, "comp-emissions-unknown"),
	}
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, batch))
	require.EqualValues(t, 2, dimensionalCount(t, ctx, pool, org, tenant))

	// Independent oracle: the stored text, read by SQL rather than the store.
	var quantity, lower, upper, precision, factorVersion, formula string
	require.NoError(t, pool.QueryRow(ctx, `SELECT quantity_text, bounds_lower_text, bounds_upper_text, precision_kind, factor_version, formula FROM dimensional_components WHERE org_id = $1 AND tenant_id = $2 AND component_id = 'comp-emissions-modeled'`,
		org, tenant).Scan(&quantity, &lower, &upper, &precision, &factorVersion, &formula))
	require.Equal(t, "0.966", quantity)
	require.Equal(t, "0.7", lower)
	require.Equal(t, "1.4", upper)
	require.Equal(t, "estimated", precision)
	require.Equal(t, "1", factorVersion)
	require.Equal(t, digest, formula)

	var unknownQuantity, unknownBounds *string
	var unknownPrecision string
	require.NoError(t, pool.QueryRow(ctx, `SELECT quantity_text, bounds_lower_text, precision_kind FROM dimensional_components WHERE org_id = $1 AND tenant_id = $2 AND component_id = 'comp-emissions-unknown'`,
		org, tenant).Scan(&unknownQuantity, &unknownBounds, &unknownPrecision))
	require.Nil(t, unknownQuantity, "NULL, not the text 0")
	require.Nil(t, unknownBounds)
	require.Equal(t, "unknown", unknownPrecision)

	// The store reads the same facts back.
	stored, total, err := store.ListDimensionalComponents(ctx, org, tenant, DimensionalComponentFilters{})
	require.NoError(t, err)
	require.EqualValues(t, 2, total)
	require.ElementsMatch(t, batch, stored)

	// An exact replay stores nothing more.
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, batch))
	require.EqualValues(t, 2, dimensionalCount(t, ctx, pool, org, tenant))

	// Known-red control at the writer: an unknown result carrying a
	// quantity fails the component contract before any statement runs.
	zero, err := dimensions.ParseDecimal("0")
	require.NoError(t, err)
	forbidden := emissionComponent(t, absent, digest, unknown, "comp-emissions-zero")
	forbidden.Quantity = &zero
	require.ErrorContains(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{forbidden}), "quantity must be absent when precision is unknown")
	require.EqualValues(t, 2, dimensionalCount(t, ctx, pool, org, tenant))
}
