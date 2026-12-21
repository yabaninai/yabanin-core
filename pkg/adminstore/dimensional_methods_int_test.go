package adminstore

// Database-gated coverage for calculation methods: skipped in -short and
// serialized on the package mutex (openAdminTestPool). The container login
// bypasses RLS, so the SQL oracles here read the scoped tables directly and
// the explicit store predicates are the only scope under test.

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/stretchr/testify/require"
)

// methodDocumentV2 halves the price of methodDocumentV1: fee * 2.
const methodDocumentV2 = `{"method_id":"usage.credits","version":2,"unit":"credit","inputs":[{"name":"fee","meter":"usage.cost","unit":"USD"}],"steps":[{"id":"credit","op":"multiply","of":["fee"],"by":"2","unit":"credit"}],"rounding":"exact","scale":8}`

// methodDocumentOtherBytes prices the fee at 4 under the same id and
// version as methodDocumentV1: another organization may hold its own bytes
// there.
const (
	methodDocumentOtherBytes = `{"method_id":"usage.credits","version":1,"unit":"credit","inputs":[{"name":"fee","meter":"usage.cost","unit":"USD"}],"steps":[{"id":"credit","op":"multiply","of":["fee"],"by":"4","unit":"credit"}],"rounding":"exact","scale":8}`
	methodOtherBytesDigest   = "c9cfb9e941f295d750426d1b89a97d66b3449981f4aa59f0fa2c7ded4e8f65ed"
)

// methodStandPairBinding is the stored spelling of feeBinding(): one input
// whose two references stand in identity order. methodStandPairID is v1
// applied to it — the SHA-256 of the digest, a colon and that binding —
// for the stand's identities; the unit suite's methodPairID prices the
// frozen pair comp-r and comp-s.
const (
	methodStandPairBinding = `[{"input":"fee","refs":[{"event_id":"evt-frozen-1","component_id":"comp-usd-fee"},{"event_id":"evt-method-2","component_id":"comp-method-2"}]}]`
	methodStandPairID      = "calc:3c2e932b639921eef28217f84f789fd1d4449b2d26e151d949b0eb6a3f0a3747"
)

// methodDocumentUSD doubles a USD fee and yields USD: its result carries the
// meter and the unit of its own input, so only its result marks tell it
// from a delivered observation.
const methodDocumentUSD = `{"method_id":"usage.cost","version":1,"unit":"USD","inputs":[{"name":"fee","meter":"usage.cost","unit":"USD"}],"steps":[{"id":"double","op":"multiply","of":["fee"],"by":"2","unit":"USD"}],"rounding":"exact","scale":8}`

type methodPGStand struct {
	store              *Store
	pool               *pgxpool.Pool
	org, other, tenant string
	refs               []ObservationRef
}

// newMethodObservationStand stores two provisional USD observations of one
// request, 0.02 and 0.03, for the first organization.
func newMethodObservationStand(t *testing.T) methodPGStand {
	t.Helper()
	ctx := context.Background()
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	org, other := dimensionalTestOrgs(t, ctx, pool)
	a := dimensionalFrozenComponents(t)[0]
	larger, err := dimensions.ParseDecimal("0.03")
	require.NoError(t, err)
	b := a
	b.EventID, b.ComponentID, b.Quantity = "evt-method-2", "comp-method-2", &larger
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{a, b}))
	return methodPGStand{store, pool, org, other, a.TenantID,
		[]ObservationRef{{EventID: a.EventID, ComponentID: a.ComponentID}, {EventID: b.EventID, ComponentID: b.ComponentID}}}
}

// newMethodPGStand is newMethodObservationStand with method version 1
// admitted for the first organization.
func newMethodPGStand(t *testing.T) methodPGStand {
	t.Helper()
	w := newMethodObservationStand(t)
	pin, err := w.store.RegisterDimensionalMethod(context.Background(), w.org, []byte(methodDocumentV1))
	require.NoError(t, err)
	require.Equal(t, methodV1Pin, pin)
	return w
}

// feeBinding binds both observations to the fee input, newest event first.
func (w methodPGStand) feeBinding() []MethodBinding {
	return []MethodBinding{{Input: "fee", Refs: []ObservationRef{w.refs[1], w.refs[0]}}}
}

func skipWithoutMethodDatabase(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
}

func TestDimensionalMethods_RegistrationIsImmutableAndOrgScoped_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	w := newMethodPGStand(t)
	ctx := context.Background()

	pin, err := w.store.RegisterDimensionalMethod(ctx, w.org, []byte(methodDocumentV1))
	require.NoError(t, err)
	require.Equal(t, methodV1Pin, pin, "the same bytes are the same version")
	_, err = w.store.RegisterDimensionalMethod(ctx, w.org, []byte(methodDocumentV1+" "))
	require.ErrorContains(t, err, "is immutable")

	var document []byte
	var digest string
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT document, digest FROM dimensional_methods WHERE org_id = $1 AND method_id = 'usage.credits' AND version = 1`,
		w.org).Scan(&document, &digest))
	// Exact bytes, not an equivalent document: the digest is computed over them.
	require.True(t, bytes.Equal([]byte(methodDocumentV1), document),
		"the admitted bytes are stored as they were, got %s", document)
	require.Equal(t, methodV1Digest, digest, "the column derives the same digest")

	_, err = w.pool.Exec(ctx, `UPDATE dimensional_methods SET document = $2 WHERE org_id = $1`, w.org, []byte(methodDocumentV2))
	require.ErrorContains(t, err, "immutable", "a stored version is never updated")
	_, err = w.pool.Exec(ctx, `DELETE FROM dimensional_methods WHERE org_id = $1`, w.org)
	require.ErrorContains(t, err, "immutable", "a stored version is never deleted while its organization exists")

	pin, err = w.store.RegisterDimensionalMethod(ctx, w.other, []byte(methodDocumentV1))
	require.NoError(t, err)
	require.Equal(t, methodV1Pin, pin, "a pin names bytes; the organization is the scope")
}

func TestDimensionalMethods_OrganizationDeletionRetiresItsMethods_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	w := newMethodPGStand(t)
	ctx := context.Background()

	_, err := w.pool.Exec(ctx, `DELETE FROM organizations WHERE id::text = $1`, w.org)
	require.NoError(t, err, "removing the organization also retires its methods")
	var methods, components int
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_methods WHERE org_id = $1::uuid`, w.org).Scan(&methods))
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_components WHERE org_id = $1::uuid`, w.org).Scan(&components))
	require.Zero(t, methods)
	require.Zero(t, components)
}

// TestDimensionalMethods_ScopeIsPinnedByTheOrganization_Integration: this
// login bypasses RLS, so the explicit predicates are the scope. Two
// organizations hold the same observation identity under the same tenant
// and the same (method, version) with other bytes, and the first
// organization also holds the stand's second observation; each application
// reads only its own document and its own observations and appends exactly
// one result.
func TestDimensionalMethods_ScopeIsPinnedByTheOrganization_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	w := newMethodObservationStand(t)
	a := dimensionalFrozenComponents(t)[0]
	fortyCents, err := dimensions.ParseDecimal("0.4")
	require.NoError(t, err)
	theirs := a
	theirs.Quantity = &fortyCents
	require.NoError(t, w.store.StoreDimensionalComponents(ctx, w.other, []dimensions.Component{theirs}))
	_, err = w.store.RegisterDimensionalMethod(ctx, w.org, []byte(methodDocumentV1))
	require.NoError(t, err)
	theirPin, err := w.store.RegisterDimensionalMethod(ctx, w.other, []byte(methodDocumentOtherBytes))
	require.NoError(t, err)
	require.Equal(t, dimensions.MethodPin{MethodID: "usage.credits", Version: 1, Digest: methodOtherBytesDigest}, theirPin)

	binding := []MethodBinding{{Input: "fee", Refs: []ObservationRef{w.refs[0]}}}
	here, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, binding, "")
	require.NoError(t, err)
	require.Equal(t, "0.06", here.Quantity.String(), "0.02 USD * 3: this organization's observation under its document")
	there, err := w.store.ApplyDimensionalMethod(ctx, w.other, w.tenant, theirPin, binding, "")
	require.NoError(t, err)
	require.Equal(t, "1.6", there.Quantity.String(), "0.4 USD * 4: the other organization's")
	require.EqualValues(t, 3, dimensionalCount(t, ctx, w.pool, w.org, w.tenant), "the stand's two observations and one result here")
	require.EqualValues(t, 2, dimensionalCount(t, ctx, w.pool, w.other, w.tenant), "one observation and one result there")
}

func TestDimensionalMethods_AppendReplayAndCorrection_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	w := newMethodPGStand(t)
	ctx := context.Background()

	result, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.NoError(t, err)
	// (0.02 + 0.03) USD * 3 = 0.15 credits; provisional observations keep the result provisional.
	require.Equal(t, "0.15", result.Quantity.String())
	require.Equal(t, methodStandPairID, result.ComponentID)
	require.Equal(t, dimensions.LifecycleProvisional, result.Lifecycle)

	var quantity, digest, version string
	var bound bool
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT quantity_text, formula, factor_version, method_inputs = $4::jsonb FROM dimensional_components WHERE org_id = $1 AND tenant_id = $2 AND component_id = $3`,
		w.org, w.tenant, result.ComponentID, methodStandPairBinding).Scan(&quantity, &digest, &version, &bound))
	require.Equal(t, "0.15", quantity)
	require.Equal(t, methodV1Digest, digest)
	require.Equal(t, "1", version)
	require.True(t, bound, "the result carries the input and both observations it was computed from")

	replayed, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.NoError(t, err)
	require.Equal(t, result, replayed, "the same application answers with the stored result")
	require.EqualValues(t, 3, dimensionalCount(t, ctx, w.pool, w.org, w.tenant), "two observations, one result")

	v2, err := w.store.RegisterDimensionalMethod(ctx, w.org, []byte(methodDocumentV2))
	require.NoError(t, err)
	corrected, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, v2, w.feeBinding(), result.ComponentID)
	require.NoError(t, err)
	// (0.02 + 0.03) USD * 2 = 0.10 credits.
	require.Equal(t, "0.1", corrected.Quantity.String())
	require.Equal(t, dimensions.LifecycleCorrected, corrected.Lifecycle)
	var predecessor, previousQuantity string
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT n.corrects_event_id, p.quantity_text FROM dimensional_components n JOIN dimensional_components p ON (p.org_id, p.tenant_id, p.event_id, p.component_id) = (n.org_id, n.tenant_id, n.corrects_event_id, n.corrects_component_id) WHERE n.org_id = $1 AND n.tenant_id = $2 AND n.component_id = $3`,
		w.org, w.tenant, corrected.ComponentID).Scan(&predecessor, &previousQuantity))
	require.Equal(t, result.EventID, predecessor)
	require.Equal(t, "0.15", previousQuantity, "a reported result is never rewritten")

	again, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.NoError(t, err)
	require.Equal(t, result, again, "version 1 still replays to its own value")
	require.EqualValues(t, 4, dimensionalCount(t, ctx, w.pool, w.org, w.tenant))
}

// TestDimensionalMethods_RefuseForeignAndMissingInputs_Integration: every
// refusal below leaves the tenant's rows untouched.
func TestDimensionalMethods_RefuseForeignAndMissingInputs_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	w := newMethodPGStand(t)
	ctx := context.Background()
	forged := dimensions.MethodPin{MethodID: "usage.credits", Version: 1, Digest: strings.Repeat("0", 64)}
	missing := append(slices.Clone(w.refs), ObservationRef{EventID: "evt-nowhere", ComponentID: "comp-nowhere"})

	for _, tc := range []struct {
		name        string
		org, tenant string
		pin         dimensions.MethodPin
		refs        []ObservationRef
	}{
		{"another tenant", w.org, "unrelated", methodV1Pin, w.refs},
		{"another organization", w.other, w.tenant, methodV1Pin, w.refs},
		{"a forged digest", w.org, w.tenant, forged, w.refs},
		{"a missing observation", w.org, w.tenant, methodV1Pin, missing},
	} {
		_, err := w.store.ApplyDimensionalMethod(ctx, tc.org, tc.tenant, tc.pin, []MethodBinding{{Input: "fee", Refs: tc.refs}}, "")
		require.Error(t, err, tc.name)
	}
	require.EqualValues(t, 2, dimensionalCount(t, ctx, w.pool, w.org, w.tenant), "a refused application stores nothing")
}

// TestDimensionalMethods_ApplyRunsUnderTheApplicationRole_Integration: the
// production posture — yabanin_app, NOBYPASSRLS, FORCE row security — runs
// every statement of an application inside the organization its transaction
// pins: the document, each observation, the result INSERT and the write-once
// bind, which must still touch exactly one row. For another organization the
// same role finds neither this document nor these observations.
func TestDimensionalMethods_ApplyRunsUnderTheApplicationRole_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	w := newMethodPGStand(t)
	app := New(testdbPostgresApp(t), slog.Default(), nil)

	result, err := app.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.NoError(t, err)
	require.Equal(t, "0.15", result.Quantity.String())
	var bound bool
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT method_inputs = $4::jsonb FROM dimensional_components WHERE org_id = $1 AND tenant_id = $2 AND component_id = $3`,
		w.org, w.tenant, result.ComponentID, methodStandPairBinding).Scan(&bound))
	require.True(t, bound, "the bind landed under row security")
	replayed, err := app.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.NoError(t, err)
	require.Equal(t, result, replayed, "the application role replays too")

	_, err = app.ApplyDimensionalMethod(ctx, w.other, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.ErrorContains(t, err, "load dimensional method", "row security hides the other organization's document")
	_, err = app.RegisterDimensionalMethod(ctx, w.other, []byte(methodDocumentV1))
	require.NoError(t, err, "the application role registers inside its own organization")
	_, err = app.ApplyDimensionalMethod(ctx, w.other, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.ErrorContains(t, err, "load observation", "row security hides the other organization's observations")
	require.EqualValues(t, 3, dimensionalCount(t, ctx, w.pool, w.org, w.tenant))
	require.EqualValues(t, 0, dimensionalCount(t, ctx, w.pool, w.other, w.tenant))
}

// TestDimensionalMethods_ResultNeverFeedsAMethod_Integration: the result
// carries its input's meter and unit, so only its result marks keep it out
// of an observation load. The refusal names the load, not the unit rule.
func TestDimensionalMethods_ResultNeverFeedsAMethod_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	w := newMethodObservationStand(t)
	pin, err := w.store.RegisterDimensionalMethod(ctx, w.org, []byte(methodDocumentUSD))
	require.NoError(t, err)
	delivered := []MethodBinding{{Input: "fee", Refs: []ObservationRef{w.refs[0]}}}

	result, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, pin, delivered, "")
	require.NoError(t, err)
	require.Equal(t, "0.04", result.Quantity.String(), "0.02 USD * 2")
	require.Equal(t, "usage.cost", result.Meter, "the result is an observation-shaped row")
	require.Equal(t, "USD", result.Unit)

	var kind string
	var bound bool
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT source_kind, method_inputs IS NOT NULL FROM dimensional_components WHERE org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4`,
		w.org, w.tenant, result.EventID, result.ComponentID).Scan(&kind, &bound))
	require.Equal(t, methodSourceKind, kind)
	require.True(t, bound, "the result carries the observation set it was computed from")

	_, err = w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{{EventID: result.EventID, ComponentID: result.ComponentID}}}}, "")
	require.ErrorContains(t, err, "load observation", "the result is refused as an observation, not as a foreign unit")
	require.EqualValues(t, 3, dimensionalCount(t, ctx, w.pool, w.org, w.tenant), "the stand's two observations and one result: a refused application stores nothing")

	again, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, pin, delivered, "")
	require.NoError(t, err)
	require.Equal(t, result, again, "the delivered observation of the same meter and unit still feeds the method")
}

// TestDimensionalMethods_ResultIsNotARegisteredMeter_Integration: a result
// is stored although its meter — the method id — has no row in the meter
// registry, and applying a method leaves the registry untouched. The method
// document is the result meter's registry: it pins the unit immutably.
func TestDimensionalMethods_ResultIsNotARegisteredMeter_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	w := newMethodPGStand(t)
	ctx := context.Background()

	result, err := w.store.ApplyDimensionalMethod(ctx, w.org, w.tenant, methodV1Pin, w.feeBinding(), "")
	require.NoError(t, err)
	meters, err := w.store.ListDimensionalMeters(ctx, w.org)
	require.NoError(t, err)
	require.Empty(t, meters, "applying a method registers no meter")
	var registered int
	// Other tests may register the same method id in their own organizations.
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_meters WHERE meter = $1 AND org_id = $2`, result.Meter, w.org).Scan(&registered))
	require.Zero(t, registered, "the result meter is the method id")
}
