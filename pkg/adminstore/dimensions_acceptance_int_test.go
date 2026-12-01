package adminstore

// Real-database acceptance of the dimensional persistence contract: exact
// replay, restart, tenant isolation, append-only corrections and coexistence
// with the monetary ledger. Fixtures are hand-written JSON with hand-counted
// oracles; every persisted effect is asserted through raw SQL on the
// package's disposable, fully migrated stand (same helper and gate as
// dimensions_int_test.go), never through the store's readers alone. A
// restart closes the live store's pool and opens a fresh store over a new
// pool: no service wires this store yet, so a caller-process restart is out
// of scope here.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

// acceptanceAlphaJSON is the primary tenant's delivery: the contract's
// mixed-precision request (USD 0.02, 3 credits, energy 0.4-0.6 Wh, unknown
// emissions), a second row under the same cost.usd id, and the correction
// chain cost.usd.chain -> cost.usd.v2 -> cost.usd.v3. Exact usage.cost sums
// to 0.345 by hand: 0.02 + 0.10 + 0.07 + 0.075 + 0.08.
const acceptanceAlphaJSON = `[
  {"component_id":"cost.usd","event_id":"evt-1001","request_id":"req-1001","tenant_id":"team-alpha",
   "meter":"usage.cost","unit":"USD","quantity":"0.02",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:00:00.000000001Z","effective_time":"2026-11-30T09:00:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"},
  {"component_id":"credits","event_id":"evt-1001","request_id":"req-1001","tenant_id":"team-alpha",
   "meter":"usage.credits","unit":"credits","quantity":"3",
   "source_kind":"internal","source_ref":"wallet-settlement","method":"internal-meter","factor_version":"ledger-v1",
   "event_time":"2026-11-30T09:00:00.000000001Z","effective_time":"2026-11-30T09:00:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"},
  {"component_id":"energy.wh","event_id":"evt-1001","request_id":"req-1001","tenant_id":"team-alpha",
   "meter":"energy.grid","unit":"Wh","bounds":{"lower":"0.4","upper":"0.6"},
   "source_kind":"estimate","source_ref":"cpu-seconds","method":"allocation-share","formula":"cpu_seconds*0.8",
   "factor_version":"ef-v4","event_time":"2026-11-30T09:00:00.000000001Z","effective_time":"2026-11-30T09:00:00.000000001Z",
   "boundary":"allocation","allocation_basis":"cpu-seconds","precision":"estimated","lifecycle":"provisional"},
  {"component_id":"co2e","event_id":"evt-1001","request_id":"req-1001","tenant_id":"team-alpha",
   "meter":"emissions.co2e","unit":"gCO2e",
   "source_kind":"estimate","source_ref":"grid-mix","method":"factor-lookup",
   "event_time":"2026-11-30T09:00:00.000000001Z","effective_time":"2026-11-30T09:00:00.000000001Z",
   "boundary":"allocation","precision":"unknown","lifecycle":"provisional"},
  {"component_id":"cost.usd","event_id":"evt-1005","request_id":"req-1005","tenant_id":"team-alpha",
   "meter":"usage.cost","unit":"USD","quantity":"0.10",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:05:00.000000001Z","effective_time":"2026-11-30T09:05:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"},
  {"component_id":"cost.usd.chain","event_id":"evt-1002","request_id":"req-1002","tenant_id":"team-alpha",
   "meter":"usage.cost","unit":"USD","quantity":"0.07",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:10:00.000000001Z","effective_time":"2026-11-30T09:10:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"},
  {"component_id":"cost.usd.v2","event_id":"evt-1003","request_id":"req-1003","tenant_id":"team-alpha",
   "meter":"usage.cost","unit":"USD","quantity":"0.075",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:15:00.000000001Z","effective_time":"2026-11-30T09:15:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"corrected",
   "corrects_component_id":"cost.usd.chain","coverage_meters":["usage.cost"]},
  {"component_id":"cost.usd.v3","event_id":"evt-1004","request_id":"req-1004","tenant_id":"team-alpha",
   "meter":"usage.cost","unit":"USD","quantity":"0.08",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:20:00.000000001Z","effective_time":"2026-11-30T09:20:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"corrected",
   "corrects_component_id":"cost.usd.v2","coverage_meters":["usage.cost"]}
]`

// acceptanceAlpha2JSON and acceptanceBetaJSON shadow the primary delivery
// under the same event and component ids: a similarly named tenant of the
// same organization, then the same tenant name under another organization.
const acceptanceAlpha2JSON = `[
  {"component_id":"cost.usd","event_id":"evt-1001","request_id":"req-1001","tenant_id":"team-alpha-2",
   "meter":"usage.cost","unit":"USD","quantity":"9.99",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:00:00.000000001Z","effective_time":"2026-11-30T09:00:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"}
]`

const acceptanceBetaJSON = `[
  {"component_id":"cost.usd","event_id":"evt-1001","request_id":"req-1001","tenant_id":"team-alpha",
   "meter":"usage.cost","unit":"USD","quantity":"1.25",
   "source_kind":"gateway","source_ref":"provider-usage","method":"provider-report","factor_version":"tariff-2026-11",
   "event_time":"2026-11-30T09:00:00.000000001Z","effective_time":"2026-11-30T09:00:00.000000001Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"}
]`

// acceptanceChainStart indexes the chain's first link (P, C1, C2) in alpha.
const acceptanceChainStart = 5

// acceptanceWorkers is the number of same-identity deliveries the concurrent
// cases release at once; the stand's pool holds one connection per worker.
const acceptanceWorkers = 6

// acceptanceDeadline bounds every store call of the concurrent cases, so a
// delivery stuck on a lock fails as a deadline error instead of hanging.
const acceptanceDeadline = 60 * time.Second

// acceptanceReachDeadline bounds the pg_locks poll that proves a delivery
// reached the admission boundary.
const acceptanceReachDeadline = 5 * time.Second

// acceptancePermutationSeeds drive the generated identifier permutations.
var acceptancePermutationSeeds = []int64{7, 41, 90210}

// acceptanceDenials are correction payloads whose predecessor reference
// must not resolve: the typed reason and the same-tenant candidate count
// are fixed here, before any store call.
var acceptanceDenials = []acceptanceDenial{
	{id: "missing", event: "2001", meter: "usage.cost", corrects: "cost.usd.nosuch", want: CorrectionTargetMissing},
	{id: "foreign org reads as missing, never cross-tenant", orgB: true, event: "2002", meter: "usage.cost", corrects: "cost.usd.chain", want: CorrectionTargetMissing},
	{id: "cross-tenant", tenant2: true, event: "2003", meter: "usage.cost", corrects: "cost.usd.chain", want: CorrectionTargetCrossTenant, matches: 1},
	{id: "ambiguous", event: "2004", meter: "usage.cost", corrects: "cost.usd", want: CorrectionTargetAmbiguous, matches: 2},
	{id: "invalid pair", event: "2005", meter: "usage.credits", corrects: "cost.usd.chain", want: CorrectionTargetInvalidPair, matches: 1},
}

type acceptanceDenial struct {
	id       string
	orgB     bool
	tenant2  bool
	event    string
	meter    string
	corrects string
	want     DimensionalCorrectionTargetReason
	matches  int64
}

// acceptanceIDs names the fixture's identifiers under one permutation; the
// empty suffix is the fixed reproducer.
type acceptanceIDs struct{ suffix string }

func (i acceptanceIDs) tenant() string          { return acceptanceTag("team-alpha", "-", i.suffix) }
func (i acceptanceIDs) tenant2() string         { return acceptanceTag("team-alpha-2", "-", i.suffix) }
func (i acceptanceIDs) event(n string) string   { return acceptanceTag("evt-"+n, "-", i.suffix) }
func (i acceptanceIDs) request(n string) string { return acceptanceTag("req-"+n, "-", i.suffix) }
func (i acceptanceIDs) comp(name string) string { return acceptanceTag(name, ".", i.suffix) }

// acceptanceTag derives one permuted identifier: names stay similarly
// named across permutations, and an absent reference stays absent.
func acceptanceTag(base, sep, suffix string) string {
	if base == "" || suffix == "" {
		return base
	}
	return base + sep + suffix
}

// acceptanceRename permutes every identifier of a decoded fixture with one
// suffix; references follow the same bijection, so outcomes must not change.
func acceptanceRename(comps []dimensions.Component, ids acceptanceIDs) []dimensions.Component {
	out := make([]dimensions.Component, len(comps))
	for i, c := range comps {
		c.TenantID = acceptanceTag(c.TenantID, "-", ids.suffix)
		c.EventID = acceptanceTag(c.EventID, "-", ids.suffix)
		c.RequestID = acceptanceTag(c.RequestID, "-", ids.suffix)
		c.ComponentID = acceptanceTag(c.ComponentID, ".", ids.suffix)
		c.CorrectsComponentID = acceptanceTag(c.CorrectsComponentID, ".", ids.suffix)
		out[i] = c
	}
	return out
}

func acceptanceDecode(t *testing.T, doc string) []dimensions.Component {
	t.Helper()
	var comps []dimensions.Component
	require.NoError(t, json.Unmarshal([]byte(doc), &comps))
	return comps
}

func acceptanceFixtures(t *testing.T, ids acceptanceIDs) (alpha, alpha2, beta []dimensions.Component) {
	t.Helper()
	alpha = acceptanceRename(acceptanceDecode(t, acceptanceAlphaJSON), ids)
	alpha2 = acceptanceRename(acceptanceDecode(t, acceptanceAlpha2JSON), ids)
	beta = acceptanceRename(acceptanceDecode(t, acceptanceBetaJSON), ids)
	require.Len(t, alpha, 8)
	require.Len(t, alpha2, 1)
	require.Len(t, beta, 1)
	return alpha, alpha2, beta
}

// acceptanceStand is the store under test with its own pool, so a restart
// can tear it down without touching the oracle pool.
type acceptanceStand struct {
	pool  *pgxpool.Pool
	store *Store
}

func openAcceptanceStand(t *testing.T) *acceptanceStand {
	t.Helper()
	pool := testdb.PostgresPool(t, func(cfg *pgxpool.Config) { cfg.MaxConns = acceptanceWorkers + 2 })
	return &acceptanceStand{pool: pool, store: New(pool, slog.New(slog.DiscardHandler), nil)}
}

// acceptanceWorld binds two orgs, the fixture deliveries and the store
// under test; pool is the raw-SQL oracle and never the store's pool.
type acceptanceWorld struct {
	pool   *pgxpool.Pool
	orgA   string
	orgB   string
	ids    acceptanceIDs
	alpha  []dimensions.Component
	alpha2 []dimensions.Component
	beta   []dimensions.Component
	stand  *acceptanceStand
	reopen func(t *testing.T) *acceptanceStand
	rng    *rand.Rand
	money  acceptanceMoney
}

func newAcceptanceWorld(t *testing.T, ids acceptanceIDs) *acceptanceWorld {
	t.Helper()
	world := &acceptanceWorld{
		pool:   openAdminTestPool(t),
		ids:    ids,
		stand:  openAcceptanceStand(t),
		reopen: openAcceptanceStand,
	}
	world.alpha, world.alpha2, world.beta = acceptanceFixtures(t, ids)
	world.orgA, world.orgB = dimensionalTestOrgs(t, context.Background(), world.pool)
	return world
}

// newMoneyAcceptanceWorld hosts the fixture in two orgs that already carry
// the cross-domain monetary history, and snapshots that history.
func newMoneyAcceptanceWorld(t *testing.T) *acceptanceWorld {
	t.Helper()
	world := newAcceptanceWorld(t, acceptanceIDs{})
	fx := seedContractFixture(t, world.pool)
	world.orgA, world.orgB = fx.OrgA, fx.OrgB
	world.money = world.moneySnapshot(t)
	return world
}

func newPermutedAcceptanceWorld(t *testing.T, seed int64) *acceptanceWorld {
	t.Helper()
	rng := rand.New(rand.NewSource(seed)) //nolint:gosec // G404: deterministic permutation fixture, not a security boundary
	world := newAcceptanceWorld(t, acceptanceIDs{suffix: fmt.Sprintf("p%08x", rng.Uint32())})
	world.rng = rng
	if rng.Intn(2) == 1 {
		world.orgA, world.orgB = world.orgB, world.orgA // which org hosts the primary tenant is permuted too
	}
	return world
}

// restart closes the live store's pool and opens a fresh store over a new
// pool to the same database.
func (w *acceptanceWorld) restart(t *testing.T) {
	t.Helper()
	w.stand.pool.Close()
	w.stand = w.reopen(t)
}

func (w *acceptanceWorld) storeBatch(t *testing.T, ctx context.Context, org string, batch []dimensions.Component) {
	t.Helper()
	require.NoError(t, w.stand.store.StoreDimensionalComponents(ctx, org, batch))
}

func (w *acceptanceWorld) deliverAll(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	w.storeBatch(t, ctx, w.orgA, append(append([]dimensions.Component{}, w.alpha...), w.alpha2...))
	w.storeBatch(t, ctx, w.orgB, w.beta)
}

// deliverShuffled delivers the non-chain rows in a seeded order; the chain
// keeps its lineage order because a link resolves against stored rows only.
func (w *acceptanceWorld) deliverShuffled(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	loose := append([]dimensions.Component{}, w.alpha[:acceptanceChainStart]...)
	w.rng.Shuffle(len(loose), func(i, j int) { loose[i], loose[j] = loose[j], loose[i] })
	w.storeBatch(t, ctx, w.orgA, append(append(loose, w.alpha[acceptanceChainStart:]...), w.alpha2...))
	w.storeBatch(t, ctx, w.orgB, w.beta)
}

// correction re-identifies the fixture's first correction link as a new
// correction of corrects under meter, carrying the given quantity.
func (w *acceptanceWorld) correction(t *testing.T, event, meter, corrects, quantity string) dimensions.Component {
	t.Helper()
	c := w.alpha[acceptanceChainStart+1]
	c.ComponentID, c.EventID, c.RequestID = w.ids.comp("cost.usd.v9"), w.ids.event(event), w.ids.request(event)
	c.Meter, c.CorrectsComponentID, c.CoverageMeters = meter, w.ids.comp(corrects), []string{meter}
	q := mustDimensionalDecimal(t, quantity)
	c.Quantity = &q
	return c
}

// freshDelivery derives a never-stored identity from the fixture's USD fee.
func (w *acceptanceWorld) freshDelivery(t *testing.T, quantity string) []dimensions.Component {
	t.Helper()
	fresh := w.alpha[0]
	fresh.EventID, fresh.RequestID = w.ids.event("3001"), w.ids.request("3001")
	q := mustDimensionalDecimal(t, quantity)
	fresh.Quantity = &q
	return []dimensions.Component{fresh}
}

// acceptanceSeedRaw writes one exact row by raw SQL, an independent write
// path the store's lineage gate must still resolve against.
func acceptanceSeedRaw(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, tenant, event, comp, meter, unit, quantity string) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		INSERT INTO dimensional_components
			(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text,
			 source_kind, source_ref, method, factor_version,
			 event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
			 boundary, precision_kind, lifecycle)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, 'gateway', 'provider-usage', 'provider-report', 'tariff-2026-11',
		 1795515330, 1, 1795515330, 1, 'measurement', 'exact', 'provisional')`,
		org, tenant, event, comp, "req-"+event, meter, unit, quantity)
	require.NoError(t, err)
}

// acceptanceRowsDigest folds every stored row of one org into one md5;
// dropColumn names a binding column to exclude (the down state lacks it).
func acceptanceRowsDigest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, dropColumn string) string {
	t.Helper()
	var digest string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT md5(coalesce(string_agg((to_jsonb(d) - $2::text)::text, E'\n'
			ORDER BY d.tenant_id, d.event_id, d.component_id), ''))
		FROM dimensional_components d WHERE d.org_id = $1::uuid`, org, dropColumn).Scan(&digest))
	return digest
}

func (w *acceptanceWorld) rowsDigest(t *testing.T, ctx context.Context, org string) string {
	t.Helper()
	return acceptanceRowsDigest(t, ctx, w.pool, org, "")
}

// rowDigest folds every column of one stored row into one md5: the
// append-only oracle for a row a later correction supersedes.
func (w *acceptanceWorld) rowDigest(t *testing.T, ctx context.Context, org, tenant, event, comp string) string {
	t.Helper()
	var digest string
	require.NoError(t, w.pool.QueryRow(ctx, `
		SELECT md5(to_jsonb(d)::text) FROM dimensional_components d
		WHERE d.org_id = $1::uuid AND d.tenant_id = $2 AND d.event_id = $3 AND d.component_id = $4`,
		org, tenant, event, comp).Scan(&digest))
	return digest
}

func (w *acceptanceWorld) quantityText(t *testing.T, ctx context.Context, org, tenant, event, comp string) *string {
	t.Helper()
	var q *string
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT quantity_text FROM dimensional_components
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND event_id = $3 AND component_id = $4`,
		org, tenant, event, comp).Scan(&q))
	return q
}

func (w *acceptanceWorld) mustQuantity(t *testing.T, ctx context.Context, org, tenant, event, comp string) string {
	t.Helper()
	q := w.quantityText(t, ctx, org, tenant, event, comp)
	require.NotNil(t, q, "quantity of %s/%s must be present", event, comp)
	return *q
}

func (w *acceptanceWorld) boundsText(t *testing.T, ctx context.Context, org, tenant, event, comp string) (lower, upper *string) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT bounds_lower_text, bounds_upper_text FROM dimensional_components
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND event_id = $3 AND component_id = $4`,
		org, tenant, event, comp).Scan(&lower, &upper))
	return lower, upper
}

func (w *acceptanceWorld) boundEvent(t *testing.T, ctx context.Context, org, tenant, comp string) *string {
	t.Helper()
	var bound *string
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT corrects_event_id FROM dimensional_components
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND component_id = $3`,
		org, tenant, comp).Scan(&bound))
	return bound
}

func (w *acceptanceWorld) mustBoundEvent(t *testing.T, ctx context.Context, comp string) string {
	t.Helper()
	bound := w.boundEvent(t, ctx, w.orgA, w.ids.tenant(), comp)
	require.NotNil(t, bound, "%s must carry a recorded lineage binding", comp)
	return *bound
}

// setBinding rewrites one chain link's recorded binding by raw SQL: nil
// reproduces a pre-0036 row the backfill could not resolve.
func (w *acceptanceWorld) setBinding(t *testing.T, ctx context.Context, comp string, event *string) {
	t.Helper()
	_, err := w.pool.Exec(ctx,
		`UPDATE dimensional_components SET corrects_event_id = $4
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND component_id = $3`,
		w.orgA, w.ids.tenant(), comp, event)
	require.NoError(t, err)
}

// exactCostSum adds every exact usage.cost quantity in SQL: replays and
// duplicates would move it.
func (w *acceptanceWorld) exactCostSum(t *testing.T, ctx context.Context, org, tenant string) string {
	t.Helper()
	var sum string
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT COALESCE(sum(quantity_text::numeric), 0)::text FROM dimensional_components
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND meter = 'usage.cost' AND precision_kind = 'exact'`,
		org, tenant).Scan(&sum))
	return sum
}

// acceptanceOrgMoney snapshots every monetary table the fixture seeds —
// request_logs, the wallet and its transaction trail, each as a digest of
// the complete rows (an edited amount, balance-after or request reference
// changes the digest as surely as an added row) — plus SpendToday together
// with the UTC day the reading belongs to.
type acceptanceOrgMoney struct {
	logs, wallets, trail string
	spend                float64
	spendDay             string
}

type acceptanceMoney struct{ a, b acceptanceOrgMoney }

// digests keys the three table digests by table name.
func (m acceptanceOrgMoney) digests() map[string]string {
	return map[string]string{"request_logs": m.logs, "org_credits": m.wallets, "credit_transactions": m.trail}
}

func acceptanceMoneyOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, store *Store, org string) acceptanceOrgMoney {
	t.Helper()
	var m acceptanceOrgMoney
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT coalesce((SELECT string_agg(row_to_json(rl)::text, E'\n' ORDER BY rl.id)
		                  FROM request_logs rl WHERE rl.org_id::text = $1), ''),
		       coalesce((SELECT string_agg(row_to_json(w)::text, E'\n' ORDER BY w.org_id)
		                  FROM org_credits w WHERE w.org_id = $1), ''),
		       coalesce((SELECT string_agg(row_to_json(ct)::text, E'\n' ORDER BY ct.id)
		                  FROM credit_transactions ct WHERE ct.org_id = $1), '')`, org).Scan(&m.logs, &m.wallets, &m.trail))
	m.spend, m.spendDay = acceptanceSpendToday(t, ctx, store, org)
	return m
}

// acceptanceSpendToday reads SpendToday together with the UTC day the value
// belongs to. The reader takes "today" from the wall clock, so the day is
// bracketed around the read and a sample straddling midnight is retaken:
// the label provably names the window of the value it carries.
func acceptanceSpendToday(t *testing.T, ctx context.Context, store *Store, org string) (float64, string) {
	t.Helper()
	const utcDay = "2006-01-02"
	for range 3 {
		opened := time.Now().UTC().Format(utcDay)
		spend, err := store.SpendToday(ctx, org)
		require.NoError(t, err)
		if closed := time.Now().UTC().Format(utcDay); closed == opened {
			return spend, closed
		}
	}
	require.FailNow(t, "SpendToday sample straddled UTC midnight three times")
	return 0, ""
}

func (w *acceptanceWorld) moneySnapshot(t *testing.T) acceptanceMoney {
	t.Helper()
	ctx := context.Background()
	return acceptanceMoney{
		a: acceptanceMoneyOf(t, ctx, w.pool, w.stand.store, w.orgA),
		b: acceptanceMoneyOf(t, ctx, w.pool, w.stand.store, w.orgB),
	}
}

func requireAcceptanceMoneyUnchanged(t *testing.T, before, after acceptanceMoney) {
	t.Helper()
	for _, o := range []struct {
		name          string
		before, after acceptanceOrgMoney
	}{{"org A", before.a, after.a}, {"org B", before.b, after.b}} {
		require.Equal(t, o.before.logs, o.after.logs, "%s request_logs rows must be untouched", o.name)
		require.Equal(t, o.before.wallets, o.after.wallets, "%s wallet rows must be untouched", o.name)
		require.Equal(t, o.before.trail, o.after.trail, "%s credit trail rows must be untouched", o.name)
		requireSpendUnchanged(t, o.name, o.before, o.after)
	}
}

// requireSpendUnchanged: SpendToday sums since the UTC midnight of the moment
// it is read. Two samples from one day must match exactly. When the day rolled
// over between them with no write — the row digests prove that — every row
// predates the new window and the later reading is exactly zero.
func requireSpendUnchanged(t *testing.T, name string, before, after acceptanceOrgMoney) {
	t.Helper()
	if before.spendDay == after.spendDay {
		require.InDelta(t, before.spend, after.spend, 0, "%s SpendToday must be untouched", name)
		return
	}
	require.Zero(t, after.spend, "%s SpendToday must read zero once the UTC day rolls over with no write", name)
}

func (w *acceptanceWorld) requireMoneyUnchanged(t *testing.T) {
	t.Helper()
	requireAcceptanceMoneyUnchanged(t, w.money, w.moneySnapshot(t))
}

// requireOracleDetectsEdit applies one raw in-place edit to org A's ledger
// and checks that exactly the named table's digest moved.
func requireOracleDetectsEdit(t *testing.T, w *acceptanceWorld, table, sql string) {
	t.Helper()
	before := w.moneySnapshot(t).a.digests()
	_, err := w.pool.Exec(context.Background(), sql, w.orgA)
	require.NoError(t, err)
	after := w.moneySnapshot(t).a.digests()
	for name := range before {
		if name == table {
			require.NotEqual(t, before[name], after[name], "the %s digest must move", table)
			continue
		}
		require.Equal(t, before[name], after[name], "the %s digest must not move", name)
	}
}

func (w *acceptanceWorld) requireQuantities(t *testing.T, ctx context.Context) {
	t.Helper()
	primary, sibling := w.ids.tenant(), w.ids.tenant2()
	cost := w.ids.comp("cost.usd")
	require.Equal(t, "0.02", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("1001"), cost), "the contract's USD 0.02 fee stores as canonical text")
	require.Equal(t, "9.99", w.mustQuantity(t, ctx, w.orgA, sibling, w.ids.event("1001"), cost), "the similarly named tenant holds its own cost.usd")
	require.Equal(t, "1.25", w.mustQuantity(t, ctx, w.orgB, primary, w.ids.event("1001"), cost), "the same tenant name under another org holds its own cost.usd")
	require.Equal(t, "3", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("1001"), w.ids.comp("credits")))
	require.Nil(t, w.quantityText(t, ctx, w.orgA, primary, w.ids.event("1001"), w.ids.comp("co2e")), "unknown emissions stay SQL NULL, never zero")
	lower, upper := w.boundsText(t, ctx, w.orgA, primary, w.ids.event("1001"), w.ids.comp("energy.wh"))
	require.NotNil(t, lower)
	require.NotNil(t, upper)
	require.Equal(t, "0.4", *lower)
	require.Equal(t, "0.6", *upper)
	// Each chain link owns its own quantity: a sum over the tenant cannot
	// show which event carries which value.
	require.Equal(t, "0.07", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("1002"), w.ids.comp("cost.usd.chain")), "the chain's first link owns 0.07")
	require.Equal(t, "0.075", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("1003"), w.ids.comp("cost.usd.v2")), "the first correction owns 0.075")
	require.Equal(t, "0.08", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("1004"), w.ids.comp("cost.usd.v3")), "the second correction owns 0.08")
	require.Equal(t, "0.345", w.exactCostSum(t, ctx, w.orgA, primary), "hand-counted: 0.02 + 0.10 + 0.07 + 0.075 + 0.08")
}

func (w *acceptanceWorld) requireLineage(t *testing.T, ctx context.Context) {
	t.Helper()
	require.Equal(t, w.ids.event("1002"), w.mustBoundEvent(t, ctx, w.ids.comp("cost.usd.v2")), "the first link binds its predecessor's event")
	require.Equal(t, w.ids.event("1003"), w.mustBoundEvent(t, ctx, w.ids.comp("cost.usd.v3")), "the second link binds the first correction's event")
}

func (w *acceptanceWorld) requirePersistedExact(t *testing.T, ctx context.Context) {
	t.Helper()
	require.EqualValues(t, 8, dimensionalCount(t, ctx, w.pool, w.orgA, w.ids.tenant()), "org A primary tenant: five loose rows plus the three-link chain")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, w.pool, w.orgA, w.ids.tenant2()))
	require.EqualValues(t, 1, dimensionalCount(t, ctx, w.pool, w.orgB, w.ids.tenant()))
	w.requireQuantities(t, ctx)
	w.requireLineage(t, ctx)
}

func (w *acceptanceWorld) requireStoreReadsScoped(t *testing.T, ctx context.Context) {
	t.Helper()
	primary, total, err := w.stand.store.ListDimensionalComponents(ctx, w.orgA, w.ids.tenant(), DimensionalComponentFilters{})
	require.NoError(t, err)
	require.EqualValues(t, 8, total, "the primary tenant's store read returns exactly its eight rows and never another tenant's")
	require.Len(t, primary, 8)
	for _, c := range primary {
		require.Equal(t, w.ids.tenant(), c.TenantID, "no row of another tenant may appear in the primary tenant's read")
	}
	sibling, total, err := w.stand.store.ListDimensionalComponents(ctx, w.orgA, w.ids.tenant2(), DimensionalComponentFilters{})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, sibling, 1)
	require.Equal(t, "9.99", sibling[0].Quantity.String())
	foreign, total, err := w.stand.store.ListDimensionalComponents(ctx, w.orgB, w.ids.tenant(), DimensionalComponentFilters{})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, foreign, 1)
	require.Equal(t, "1.25", foreign[0].Quantity.String())
	byEvent, total, err := w.stand.store.ListDimensionalComponents(ctx, w.orgA, w.ids.tenant(),
		DimensionalComponentFilters{EventID: w.ids.event("1001")})
	require.NoError(t, err)
	require.EqualValues(t, 4, total)
	require.Len(t, byEvent, 4)
	for _, c := range byEvent {
		require.Equal(t, w.ids.event("1001"), c.EventID)
	}
}

func (w *acceptanceWorld) assertExactReplayDedups(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	beforeA, beforeB := w.rowsDigest(t, ctx, w.orgA), w.rowsDigest(t, ctx, w.orgB)
	w.deliverAll(t)
	require.Equal(t, beforeA, w.rowsDigest(t, ctx, w.orgA), "a deduplicated replay changes nothing in org A")
	require.Equal(t, beforeB, w.rowsDigest(t, ctx, w.orgB), "a deduplicated replay changes nothing in org B")
	w.requirePersistedExact(t, ctx)
}

func (w *acceptanceWorld) assertConflictingReplayRefused(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	before := w.rowsDigest(t, ctx, w.orgA)
	altered := append([]dimensions.Component{}, w.alpha...)
	q := mustDimensionalDecimal(t, "0.03")
	altered[0].Quantity = &q

	err := w.stand.store.StoreDimensionalComponents(ctx, w.orgA, altered)

	// The SQL oracle comes first: the stored payload must survive whatever
	// verdict the store returns.
	require.Equal(t, "0.02", w.mustQuantity(t, ctx, w.orgA, w.ids.tenant(), w.ids.event("1001"), w.ids.comp("cost.usd")),
		"a conflicting replay must never rewrite the stored payload")
	require.Equal(t, before, w.rowsDigest(t, ctx, w.orgA), "a conflicting replay never stores as an update")
	var conflict *DimensionalReplayConflictError
	require.Error(t, err, "a differing replay must be refused, never accepted as a dedup")
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "quantity", conflict.Field)
	require.Equal(t, w.ids.event("1001"), conflict.EventID)
	require.Equal(t, w.ids.comp("cost.usd"), conflict.ComponentID)
}

// concurrentDelivery is one set of deliveries released together through a
// start barrier; done carries one verdict per delivery.
type concurrentDelivery struct{ done chan error }

// repeatBatch clones one delivery n times for the concurrent cases.
func repeatBatch(batch []dimensions.Component, n int) [][]dimensions.Component {
	out := make([][]dimensions.Component, n)
	for i := range out {
		out[i] = batch
	}
	return out
}

// launchConcurrently parks one worker per batch at a start barrier and
// releases them only once every worker is waiting, so no delivery can run
// to completion ahead of the others; each store call is bounded by ctx.
func (w *acceptanceWorld) launchConcurrently(ctx context.Context, batches [][]dimensions.Component) concurrentDelivery {
	start, ready := make(chan struct{}), make(chan struct{}, len(batches))
	d := concurrentDelivery{done: make(chan error, len(batches))}
	for _, batch := range batches {
		go func() {
			ready <- struct{}{}
			<-start
			d.done <- w.stand.store.StoreDimensionalComponents(ctx, w.orgA, batch)
		}()
	}
	for range batches {
		<-ready
	}
	close(start)
	return d
}

// verdicts drains every worker's verdict; a delivery that never returns
// fails the case at the context deadline instead of hanging it.
func (d concurrentDelivery) verdicts(t *testing.T, ctx context.Context) []error {
	t.Helper()
	out := make([]error, 0, cap(d.done))
	for len(out) < cap(d.done) {
		select {
		case err := <-d.done:
			out = append(out, err)
		case <-ctx.Done():
			require.FailNow(t, "a delivery never returned before the case deadline",
				"%d of %d verdicts collected: %v", len(out), cap(d.done), ctx.Err())
		}
	}
	return out
}

// heldAdmission is a first admission parked uncommitted on a dedicated
// connection: invisible to every other snapshot until commit.
type heldAdmission struct {
	conn *pgxpool.Conn
	pid  int32
}

// holdFirstAdmission runs the store's own INSERT for the batch inside an open
// transaction, so the row that eventually commits is byte-identical to what
// the store's first admission writes and every concurrent duplicate of the
// identity must serialize on its key.
func (w *acceptanceWorld) holdFirstAdmission(t *testing.T, ctx context.Context, org string, batch []dimensions.Component) heldAdmission {
	t.Helper()
	conn, err := w.pool.Acquire(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
		conn.Release()
	})
	_, err = conn.Exec(ctx, "BEGIN")
	require.NoError(t, err)
	for _, c := range batch {
		_, err = conn.Exec(ctx, dimensionalInsertSQL, dimensionalInsertArgs(org, dimensionalCarrierFromComponent(c))...)
		require.NoError(t, err)
	}
	var pid int32
	require.NoError(t, conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	return heldAdmission{conn: conn, pid: pid}
}

func (h heldAdmission) commit(t *testing.T, ctx context.Context) {
	t.Helper()
	_, err := h.conn.Exec(ctx, "COMMIT")
	require.NoError(t, err)
}

// queuedOnHolderSQL counts the backends waiting on the held transaction's own
// transaction-id lock: the queue a duplicate INSERT ... ON CONFLICT joins
// while the first admission is uncommitted.
const queuedOnHolderSQL = `SELECT count(DISTINCT w.pid) FROM pg_locks w
	WHERE w.locktype = 'transactionid' AND NOT w.granted
	  AND w.transactionid = ANY (SELECT h.transactionid FROM pg_locks h
	                              WHERE h.locktype = 'transactionid' AND h.granted AND h.pid = $1)`

// requireQueuedOnHolder is the reach-proof that want deliveries reached the
// identity INSERT and are serialized on the held admission — not a timed
// guess: an independent connection polls pg_locks until the queue is that
// long, and the case fails when the deadline passes first.
func requireQueuedOnHolder(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holderPID int32, want int) {
	t.Helper()
	deadline := time.Now().Add(acceptanceReachDeadline)
	for {
		var queued int64
		require.NoError(t, pool.QueryRow(ctx, queuedOnHolderSQL, holderPID).Scan(&queued))
		if queued >= int64(want) {
			return
		}
		require.True(t, time.Now().Before(deadline), "only %d of %d deliveries queued on the held admission within %s", queued, want, acceptanceReachDeadline)
		time.Sleep(20 * time.Millisecond)
	}
}

// requireDuplicateState pins the tenant after the duplicate deliveries: one
// new row of 0.44, hence nine rows and 0.345 + 0.44 = 0.785 by hand.
func (w *acceptanceWorld) requireDuplicateState(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	primary := w.ids.tenant()
	require.EqualValues(t, 9, dimensionalCount(t, ctx, w.pool, w.orgA, primary), "exactly one admission wins; a quantity is never double-counted")
	require.Equal(t, "0.44", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("3001"), w.ids.comp("cost.usd")))
	require.Equal(t, "0.785", w.exactCostSum(t, ctx, w.orgA, primary))
}

func (w *acceptanceWorld) assertCrossTenantDenied(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	c := w.correction(t, "2003", "usage.cost", "cost.usd.chain", "0.09")
	c.TenantID = w.ids.tenant2()
	before := w.rowsDigest(t, ctx, w.orgA)
	err := w.stand.store.StoreDimensionalComponents(ctx, w.orgA, []dimensions.Component{c})
	require.Equal(t, before, w.rowsDigest(t, ctx, w.orgA), "a cross-tenant correction changes nothing")
	var target *DimensionalCorrectionTargetError
	require.Error(t, err)
	require.ErrorAs(t, err, &target)
	require.Equal(t, CorrectionTargetCrossTenant, target.Reason)
	require.EqualValues(t, 1, target.Matches)
}

func TestDimensionalAcceptance_FixedReproducerTwoOrgsExactAndIsolated(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()

	world.deliverAll(t)

	world.requirePersistedExact(t, ctx)
	world.requireStoreReadsScoped(t, ctx)
	world.requireMoneyUnchanged(t)
}

func TestDimensionalAcceptance_ReplayAndConflictAcrossRestart(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)
	rowsBefore := world.rowsDigest(t, ctx, world.orgA)
	world.requireMoneyUnchanged(t)

	world.assertExactReplayDedups(t)
	world.assertConflictingReplayRefused(t)
	world.requireMoneyUnchanged(t)

	world.restart(t)

	world.assertExactReplayDedups(t)
	world.assertConflictingReplayRefused(t)
	world.requireStoreReadsScoped(t, ctx)
	require.Equal(t, rowsBefore, world.rowsDigest(t, ctx, world.orgA), "no replay before or after the restart changed a row")
	world.requireMoneyUnchanged(t)

	// The stored binding, not a live re-resolution, defines lineage: the
	// bound link still replays once a second row makes its bare reference
	// ambiguous, while a new correction with that reference is refused.
	acceptanceSeedRaw(t, ctx, world.pool, world.orgA, world.ids.tenant(), world.ids.event("1002b"),
		world.ids.comp("cost.usd.chain"), "usage.cost", "USD", "0.11")
	world.storeBatch(t, ctx, world.orgA, world.alpha[acceptanceChainStart+1:acceptanceChainStart+2])
	world.requireLineage(t, ctx)
	bare := world.correction(t, "3002", "usage.cost", "cost.usd.chain", "0.09")
	before := world.rowsDigest(t, ctx, world.orgA)
	err := world.stand.store.StoreDimensionalComponents(ctx, world.orgA, []dimensions.Component{bare})
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the refused bare correction changes nothing")
	var target *DimensionalCorrectionTargetError
	require.Error(t, err)
	require.ErrorAs(t, err, &target)
	require.Equal(t, CorrectionTargetAmbiguous, target.Reason)
	require.EqualValues(t, 2, target.Matches)
	world.requireMoneyUnchanged(t)
}

// Phase 1 proves concurrency rather than assuming it: the first admission is
// held uncommitted while six duplicates are released through a start barrier,
// and the reach-proof shows every one queued on the held transaction before
// the commit. Phase 2 is the caller's side of a lost acknowledgement: the
// store committed, the caller never learned it and redelivers after a
// restart. No response-transport fault is injected; no service wires this
// store yet.
func TestDimensionalAcceptance_ConcurrentDuplicateDeliveryAndCommittedRedelivery(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	defer cancel()
	world.deliverAll(t)
	fresh := world.freshDelivery(t, "0.44")

	holder := world.holdFirstAdmission(t, ctx, world.orgA, fresh)
	dupes := world.launchConcurrently(ctx, repeatBatch(fresh, acceptanceWorkers))
	requireQueuedOnHolder(t, ctx, world.pool, holder.pid, acceptanceWorkers)
	require.EqualValues(t, 8, dimensionalCount(t, ctx, world.pool, world.orgA, world.ids.tenant()),
		"while the admission is held, nothing of it is visible")
	holder.commit(t, ctx)
	for _, err := range dupes.verdicts(t, ctx) {
		require.NoError(t, err, "every queued duplicate must dedup through the identity skip, never error")
	}
	world.requireDuplicateState(t)
	world.requireMoneyUnchanged(t)

	world.restart(t)
	for _, err := range world.launchConcurrently(ctx, repeatBatch(fresh, acceptanceWorkers)).verdicts(t, ctx) {
		require.NoError(t, err, "a redelivered committed identity dedups")
	}
	world.requireDuplicateState(t)
	world.requireMoneyUnchanged(t)

	altered := world.freshDelivery(t, "0.45")
	before := world.rowsDigest(t, ctx, world.orgA)
	mixed := world.launchConcurrently(ctx, append(repeatBatch(fresh, 3), repeatBatch(altered, 3)...))
	requireMixedVerdicts(t, mixed.verdicts(t, ctx), 3)
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "neither verdict writes")
	world.requireMoneyUnchanged(t)
}

// requireMixedVerdicts pins the outcome of n exact and n altered deliveries
// of one committed identity: exactly n dedups and n typed conflicts.
func requireMixedVerdicts(t *testing.T, verdicts []error, n int) {
	t.Helper()
	dedups, conflicts := 0, 0
	for _, err := range verdicts {
		if err == nil {
			dedups++
			continue
		}
		var conflict *DimensionalReplayConflictError
		require.ErrorAs(t, err, &conflict, "a non-dedup verdict must be the typed conflict")
		conflicts++
	}
	require.Equal(t, n, dedups, "exactly the exact payloads dedup")
	require.Equal(t, n, conflicts, "exactly the altered payloads conflict")
}

func TestDimensionalAcceptance_CorrectionDenialsHaveZeroEffect(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)

	for _, d := range acceptanceDenials {
		t.Run(d.id, func(t *testing.T) {
			c := world.correction(t, d.event, d.meter, d.corrects, "0.09")
			org := world.orgA
			if d.orgB {
				org = world.orgB
			}
			if d.tenant2 {
				c.TenantID = world.ids.tenant2()
			}
			beforeA, beforeB := world.rowsDigest(t, ctx, world.orgA), world.rowsDigest(t, ctx, world.orgB)

			err := world.stand.store.StoreDimensionalComponents(ctx, org, []dimensions.Component{c})

			require.Equal(t, beforeA, world.rowsDigest(t, ctx, world.orgA), "the denied correction changed nothing in org A")
			require.Equal(t, beforeB, world.rowsDigest(t, ctx, world.orgB), "the denied correction changed nothing in org B")
			var target *DimensionalCorrectionTargetError
			require.Error(t, err)
			require.ErrorAs(t, err, &target)
			require.Equal(t, d.want, target.Reason)
			require.Equal(t, d.matches, target.Matches)
			require.Equal(t, world.ids.comp(d.corrects), target.CorrectsComponentID)
		})
	}
	world.requireMoneyUnchanged(t)
}

// TestDimensionalAcceptance_ValidCorrectionAppendsAndPredecessorSurvives is
// the positive control for the denials: a resolvable correction is admitted
// as a NEW row bound to its predecessor's event, and the superseded row keeps
// its exact payload — pinned row by row, because a quantity sum cannot show
// which event owns which quantity. 0.345 + 0.09 = 0.435 by hand.
func TestDimensionalAcceptance_ValidCorrectionAppendsAndPredecessorSurvives(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)
	primary, v3 := world.ids.tenant(), world.ids.comp("cost.usd.v3")
	predecessor := world.rowDigest(t, ctx, world.orgA, primary, world.ids.event("1004"), v3)

	v9 := world.correction(t, "3010", "usage.cost", "cost.usd.v3", "0.09")
	world.storeBatch(t, ctx, world.orgA, []dimensions.Component{v9})

	require.EqualValues(t, 9, dimensionalCount(t, ctx, world.pool, world.orgA, primary), "a valid correction appends exactly one row")
	require.Equal(t, "0.435", world.exactCostSum(t, ctx, world.orgA, primary), "hand-counted: 0.02 + 0.10 + 0.07 + 0.075 + 0.08 + 0.09")
	// Count and sum above hold for an in-place edit too; only the row-level
	// pin below can tell an appended correction from a rewritten predecessor.
	require.Equal(t, predecessor, world.rowDigest(t, ctx, world.orgA, primary, world.ids.event("1004"), v3), "the superseded row survives byte-for-byte")
	require.Equal(t, "0.08", world.mustQuantity(t, ctx, world.orgA, primary, world.ids.event("1004"), v3), "the predecessor still owns its 0.08")
	require.Equal(t, "0.09", world.mustQuantity(t, ctx, world.orgA, primary, world.ids.event("3010"), world.ids.comp("cost.usd.v9")), "the correction owns its own 0.09")
	require.Equal(t, world.ids.event("1004"), world.mustBoundEvent(t, ctx, world.ids.comp("cost.usd.v9")), "the new link binds the predecessor's event")
	world.requireLineage(t, ctx)

	admitted := world.rowsDigest(t, ctx, world.orgA)
	world.storeBatch(t, ctx, world.orgA, []dimensions.Component{v9})
	require.Equal(t, admitted, world.rowsDigest(t, ctx, world.orgA), "the admitted correction replays as a dedup")
	world.requireMoneyUnchanged(t)
}

func TestDimensionalAcceptance_LegacyUnboundCorrectionReplayFailsClosed(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)
	c1 := world.alpha[acceptanceChainStart+1 : acceptanceChainStart+2]
	c2 := world.alpha[acceptanceChainStart+2:]

	world.setBinding(t, ctx, world.ids.comp("cost.usd.v2"), nil)
	before := world.rowsDigest(t, ctx, world.orgA)

	err := world.stand.store.StoreDimensionalComponents(ctx, world.orgA, c1)

	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the refused legacy replay changes nothing")
	var legacy *DimensionalLegacyCorrectionError
	require.Error(t, err)
	require.ErrorAs(t, err, &legacy)
	require.Equal(t, world.ids.comp("cost.usd.v2"), legacy.ComponentID)
	require.Equal(t, world.ids.event("1003"), legacy.EventID)
	require.Equal(t, world.ids.comp("cost.usd.chain"), legacy.CorrectsComponentID)
	world.requireMoneyUnchanged(t)

	// The successor's own binding is intact: its replay still dedups.
	world.storeBatch(t, ctx, world.orgA, c2)
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the bound successor's replay changes nothing")
	world.requireMoneyUnchanged(t)

	// Once the binding is recorded again the same replay deduplicates.
	world.setBinding(t, ctx, world.ids.comp("cost.usd.v2"), ptrString(world.ids.event("1002")))
	world.storeBatch(t, ctx, world.orgA, c1)
	world.requireLineage(t, ctx)
	world.requireMoneyUnchanged(t)
}

// TestDimensionalAcceptance_MoneyOracleDetectsInPlaceLedgerEdit keeps the
// monetary oracle honest: an edit to an existing wallet, trail or request_log
// row — invisible to a balance read or a row count — must move that table's
// digest and only that one.
func TestDimensionalAcceptance_MoneyOracleDetectsInPlaceLedgerEdit(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)

	requireOracleDetectsEdit(t, world, "credit_transactions",
		`UPDATE credit_transactions SET amount_cents = amount_cents - 1, balance_after = balance_after - 1, request_id = 'req-edited' WHERE org_id = $1`)
	requireOracleDetectsEdit(t, world, "org_credits",
		`UPDATE org_credits SET balance_cents = balance_cents + 1 WHERE org_id = $1`)
	requireOracleDetectsEdit(t, world, "request_logs",
		`UPDATE request_logs SET cost_in_usd = cost_in_usd + 1 WHERE org_id::text = $1`)
}

func TestDimensionalAcceptance_PermutedIdentifiersKeepOutcome(t *testing.T) {
	for _, seed := range acceptancePermutationSeeds {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			world := newPermutedAcceptanceWorld(t, seed)
			ctx := context.Background()
			world.deliverShuffled(t)

			world.requirePersistedExact(t, ctx)
			world.requireStoreReadsScoped(t, ctx)
			world.assertExactReplayDedups(t)
			world.assertConflictingReplayRefused(t)
			world.assertCrossTenantDenied(t)
		})
	}
}
