package adminstore

// Real-database acceptance of the dimensional persistence contract: exact
// replay, response loss after commit, restart, tenant isolation, append-only
// corrections, literal provenance and coexistence with the monetary ledger
// of the same request. Fixtures are hand-written JSON with hand-counted
// oracles; every persisted effect is asserted through raw SQL on the
// package's disposable, fully migrated stand (same helper and gate as
// dimensions_int_test.go), never through the store's readers alone. A
// restart closes the live store's pool and opens a fresh store over a new
// pool: no service wires this store yet, so a caller-process restart is out
// of scope here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/regionrouter"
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

// acceptanceRegion is the deployment region the application-role stand is
// bound to; the monetary rows seeded for that stand carry the same
// home_region, because request_logs RLS is keyed on it.
const acceptanceRegion = "sg"

// The dimensional request req-1001 shares its org/request identity with an
// already settled legacy receipt: hand-set 0.015 USD (42 ms, 10/20 tokens)
// and a 2-cent wallet charge off the fixture balance of 4988. Both are
// seeded before any dimensional admission so admission, replay and every
// denial are proven not to touch an existing receipt, charge or settlement
// of the same request.
const (
	acceptanceSharedRequestEvent = "1001"
	acceptanceSharedReceiptUSD   = 0.015
	acceptanceSharedChargeCents  = int64(-2)
	acceptanceFixtureBalance     = int64(4988)
	acceptanceSharedBalance      = acceptanceFixtureBalance + acceptanceSharedChargeCents
)

// acceptanceFixtureTrail is the wallet trail every money world starts from:
// a 5000-cent topup and a 12-cent usage leave the fixture balance. The prior
// charge's request id is bound per org: usage charges are globally unique on
// request_id (uniq_credit_transactions_usage_legacy), which is also what
// makes a second settlement of the shared request fail loudly at the database.
const acceptanceFixtureTrailSQL = `INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, request_id)
	VALUES ($1, 5000, 5000, 'topup', NULL), ($1, -12, $2, 'usage', $3)`

// acceptanceMoneyCleanupSQL removes an org's money rows in FK-safe order
// (request_logs holds a non-cascading reference to organizations).
var acceptanceMoneyCleanupSQL = []string{
	`DELETE FROM request_logs WHERE org_id::text = $1`,
	`DELETE FROM credit_transactions WHERE org_id = $1`,
	`DELETE FROM org_credits WHERE org_id = $1`,
}

// acceptancePermutationSeeds drive the generated identifier permutations.
// CM00_PERMUTATION_SEEDS (comma-separated integers) replaces the defaults,
// so a reviewer can run seeds the author never chose; a malformed value
// fails loudly rather than silently falling back.
var acceptancePermutationSeeds = acceptanceSeedsFromEnv(os.Getenv("CM00_PERMUTATION_SEEDS"))

func acceptanceSeedsFromEnv(v string) []int64 {
	if v == "" {
		return []int64{7, 41, 90210}
	}
	var seeds []int64
	seen := make(map[int64]struct{})
	for _, field := range strings.Split(v, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
		if err != nil {
			panic(fmt.Sprintf("CM00_PERMUTATION_SEEDS: %q is not an integer", field))
		}
		if _, dup := seen[n]; !dup {
			seen[n] = struct{}{}
			seeds = append(seeds, n)
		}
	}
	if len(seeds) < 3 {
		panic(fmt.Sprintf("CM00_PERMUTATION_SEEDS: need at least 3 distinct seeds, got %d (%q)", len(seeds), v))
	}
	return seeds
}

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

// openAppRoleStand opens the store under the production pool posture:
// every connection downgrades to yabanin_app (NOBYPASSRLS) and binds the
// region through regionrouter.ConfigurePool, exactly as a deployed regional
// pool is wired, so RLS governs every statement the store issues.
func openAppRoleStand(t *testing.T) *acceptanceStand {
	t.Helper()
	pool := testdb.PostgresPool(t, func(cfg *pgxpool.Config) {
		cfg.MaxConns = acceptanceWorkers + 2
		require.NoError(t, regionrouter.ConfigurePool(cfg, acceptanceRegion))
	})
	return &acceptanceStand{pool: pool, store: New(pool, slog.New(slog.DiscardHandler), nil)}
}

// errAcceptanceResponseLost is the verdict that reaches a caller whose
// transaction committed in PostgreSQL but whose response never arrived.
var errAcceptanceResponseLost = errors.New("acceptance: the response was lost after commit")

// lostVerdictDB is the store's database seam with one fault: every
// transaction still commits for real, and a successful commit's verdict is
// then replaced by errAcceptanceResponseLost. No store statement, validation
// or PostgreSQL behavior is replaced — only the caller's view of the outcome.
type lostVerdictDB struct{ pgxdb }

func (d lostVerdictDB) BeginAuditTx(ctx context.Context) (auditTx, error) {
	tx, err := d.pgxdb.BeginAuditTx(ctx)
	if err != nil {
		return nil, err
	}
	return lostVerdictTx{auditTx: tx}, nil
}

type lostVerdictTx struct{ auditTx }

func (tx lostVerdictTx) Commit(ctx context.Context) error {
	if err := tx.auditTx.Commit(ctx); err != nil {
		return err
	}
	return errAcceptanceResponseLost
}

var (
	_ pgxdb   = lostVerdictDB{}
	_ auditTx = lostVerdictTx{}
)

// openLostVerdictStand is the isolated stand whose commits succeed but
// whose verdicts never reach the caller. When appRole is true, the pool
// binds yabanin_app + acceptanceRegion via regionrouter.ConfigurePool so
// RLS governs the faulted admission too.
func openLostVerdictStand(t *testing.T, appRole bool) *acceptanceStand {
	t.Helper()
	pool := testdb.PostgresPool(t, func(cfg *pgxpool.Config) {
		cfg.MaxConns = acceptanceWorkers + 2
		if appRole {
			require.NoError(t, regionrouter.ConfigurePool(cfg, acceptanceRegion))
		}
	})
	store := newForTest(lostVerdictDB{&pgxRowsAdapter{pool}}, slog.New(slog.DiscardHandler), nil)
	return &acceptanceStand{pool: pool, store: store}
}

// acceptanceWorld binds two orgs, the fixture deliveries and the store
// under test; pool is the raw-SQL oracle and never the store's pool.
type acceptanceWorld struct {
	pool    *pgxpool.Pool
	orgA    string
	orgB    string
	ids     acceptanceIDs
	alpha   []dimensions.Component
	alpha2  []dimensions.Component
	beta    []dimensions.Component
	stand   *acceptanceStand
	reopen  func(t *testing.T) *acceptanceStand
	appRole bool
	order   []int // enumerated delivery order of the independent admissions; nil unless permuted
	money   acceptanceMoney
}

func newAcceptanceWorld(t *testing.T, ids acceptanceIDs) *acceptanceWorld {
	t.Helper()
	return newAcceptanceWorldOver(t, ids, openAcceptanceStand)
}

// newAcceptanceWorldOver hosts the fixture in two fresh orgs with the store
// opened by open (superuser, application role, ...), also used on restart.
func newAcceptanceWorldOver(t *testing.T, ids acceptanceIDs, open func(*testing.T) *acceptanceStand) *acceptanceWorld {
	t.Helper()
	world := &acceptanceWorld{
		pool:   openAdminTestPool(t),
		ids:    ids,
		stand:  open(t),
		reopen: open,
	}
	world.alpha, world.alpha2, world.beta = acceptanceFixtures(t, ids)
	world.orgA, world.orgB = dimensionalTestOrgs(t, context.Background(), world.pool)
	return world
}

// newMoneyAcceptanceWorld hosts the fixture in two orgs that already carry
// the cross-domain monetary history and a settled receipt for the shared
// request, and snapshots that history. The contract fixture files its
// request_logs rows under home_region GLOBAL.
func newMoneyAcceptanceWorld(t *testing.T) *acceptanceWorld {
	t.Helper()
	ctx := context.Background()
	world := newAcceptanceWorld(t, acceptanceIDs{})
	fx := seedContractFixture(t, world.pool)
	world.orgA, world.orgB = fx.OrgA, fx.OrgB
	seedSharedRequestMoney(t, ctx, world.pool, world.orgA, world.ids.request(acceptanceSharedRequestEvent), "GLOBAL")
	world.money = world.moneySnapshot(t, ctx)
	return world
}

// newAppRoleAcceptanceWorld runs the store itself as yabanin_app over the
// same fixture and the same shared-request money (filed in the bound region).
func newAppRoleAcceptanceWorld(t *testing.T) *acceptanceWorld {
	t.Helper()
	world := newAcceptanceWorldOver(t, acceptanceIDs{}, openAppRoleStand)
	world.appRole = true
	ctx := context.Background()
	for _, org := range []string{world.orgA, world.orgB} {
		seedFixtureBalanceWallet(t, ctx, world.pool, org)
	}
	seedSharedRequestMoney(t, ctx, world.pool, world.orgA, world.ids.request(acceptanceSharedRequestEvent), acceptanceRegion)
	world.money = world.moneySnapshot(t, ctx)
	return world
}

// acceptanceFactorials[i] is i! for unranking the independent admissions.
var acceptanceFactorials = [...]int64{1, 1, 2, 6, 24, 120}

// acceptanceSuffix renders the seed's 64 bits, two's complement included, as
// the identifier suffix without leaving int64: every bit takes part, so no
// two seeds share an identity.
func acceptanceSuffix(seed int64) string {
	high, low := seed>>32, seed&(1<<32-1)
	if high < 0 {
		high += 1 << 32
	}
	return fmt.Sprintf("p%08x%08x", high, low)
}

// acceptanceHostsSwapped reports which organization hosts the primary tenant
// for a seed: bit 16, above every bit the delivery rank consumes, so the host
// choice never reduces to the seed's parity.
func acceptanceHostsSwapped(seed int64) bool {
	return seed>>16&1 == 1
}

// acceptanceOrder unranks the delivery order of the n independent admissions:
// the factorial-number-system digits of the seed modulo n! select each next
// row, so every rank is one distinct ordering and no random source exists.
func acceptanceOrder(seed int64, n int) []int {
	available := make([]int, n)
	for i := range available {
		available[i] = i
	}
	rank := seed % acceptanceFactorials[n]
	if rank < 0 {
		rank += acceptanceFactorials[n]
	}
	order := make([]int, 0, n)
	for remaining := n; remaining > 0; remaining-- {
		factorial := acceptanceFactorials[remaining-1]
		next := rank / factorial
		order = append(order, available[next])
		available = append(available[:next], available[next+1:]...)
		rank %= factorial
	}
	return order
}

// newPermutedAcceptanceWorld is the enumerated world of one seed: every
// identifier carries the seed's full suffix, the host organization comes from
// bit 16 and the independent admissions from the unranked order. Nothing is
// random; a seed names exactly one world.
func newPermutedAcceptanceWorld(t *testing.T, seed int64) *acceptanceWorld {
	t.Helper()
	world := newAcceptanceWorld(t, acceptanceIDs{suffix: acceptanceSuffix(seed)})
	if acceptanceHostsSwapped(seed) {
		world.orgA, world.orgB = world.orgB, world.orgA // which org hosts the primary tenant is permuted too
	}
	world.order = acceptanceOrder(seed, acceptanceChainStart)
	return world
}

// seedFixtureBalanceWallet seeds the wallet at the fixture balance with the
// consistent trail the money worlds assume, and owns the teardown of the
// org's money rows (the contract fixture cleans up its own).
func seedFixtureBalanceWallet(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org string) {
	t.Helper()
	_, err := pool.Exec(ctx, `INSERT INTO org_credits (org_id, balance_cents) VALUES ($1, $2)`, org, acceptanceFixtureBalance)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, acceptanceFixtureTrailSQL, org, acceptanceFixtureBalance, "req-prior-"+org)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, q := range acceptanceMoneyCleanupSQL {
			_, err := pool.Exec(ctx, q, org)
			require.NoError(t, err, "money seed cleanup")
		}
	})
}

// seedSharedRequestMoney settles the legacy receipt and the wallet charge of
// the shared request under org, before any dimensional admission. The wallet
// must stand at the fixture balance: the charge becomes the trail's newest
// row and the literal read-back pins assume exactly that trail.
func seedSharedRequestMoney(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, requestID, homeRegion string) {
	t.Helper()
	_, err := pool.Exec(ctx, `
		INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms,
			tokens_in, tokens_out, request_id, cost_in_usd, cost_status)
		VALUES ($1::uuid, $2, 'm-smart', 'm-smart', 200, 42, 10, 20, $3, $4::numeric, 'priced')`,
		org, homeRegion, requestID, acceptanceSharedReceiptUSD)
	require.NoError(t, err)
	var balance int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT balance_cents FROM org_credits WHERE org_id = $1`, org).Scan(&balance))
	require.Equal(t, acceptanceFixtureBalance, balance, "the shared-request charge assumes the fixture wallet balance")
	_, err = pool.Exec(ctx, `UPDATE org_credits SET balance_cents = balance_cents + $2 WHERE org_id = $1`, org, acceptanceSharedChargeCents)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `
		INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, request_id)
		VALUES ($1, $2, $3, 'usage', $4)`, org, acceptanceSharedChargeCents, acceptanceSharedBalance, requestID)
	require.NoError(t, err)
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

// deliverShuffled delivers the independent admissions in the enumerated
// order; the chain follows last in lineage order because a link resolves
// against stored rows only.
func (w *acceptanceWorld) deliverShuffled(t *testing.T) {
	t.Helper()
	require.Len(t, w.order, acceptanceChainStart, "deliverShuffled needs an enumerated world")
	ctx := context.Background()
	loose := make([]dimensions.Component, acceptanceChainStart)
	for position, index := range w.order {
		loose[position] = w.alpha[index]
	}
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
func (w *acceptanceWorld) freshDelivery(t *testing.T, event, quantity string) []dimensions.Component {
	t.Helper()
	fresh := w.alpha[0]
	fresh.EventID, fresh.RequestID = w.ids.event(event), w.ids.request(event)
	q := mustDimensionalDecimal(t, quantity)
	fresh.Quantity = &q
	return []dimensions.Component{fresh}
}

// freshBetaDelivery derives a never-stored identity under org B's tenant of
// the same name, so an identity can be lost and replayed per org.
func (w *acceptanceWorld) freshBetaDelivery(t *testing.T, event, quantity string) []dimensions.Component {
	t.Helper()
	fresh := w.beta[0]
	fresh.EventID, fresh.RequestID = w.ids.event(event), w.ids.request(event)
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

// acceptanceRowsAgg folds every stored row of one org into one ordered text
// — every column, so an in-place edit moves it exactly like an added row;
// $2 names a binding column to exclude (the down state lacks it).
const acceptanceRowsAgg = `coalesce(string_agg((to_jsonb(d) - $2::text)::text, E'\n'
		ORDER BY d.tenant_id, d.event_id, d.component_id), '')`

// acceptanceRowsDigest is the md5 of acceptanceRowsAgg: the compact
// unchanged-rows oracle.
func acceptanceRowsDigest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, dropColumn string) string {
	t.Helper()
	var digest string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT md5(`+acceptanceRowsAgg+`) FROM dimensional_components d WHERE d.org_id = $1::uuid`, org, dropColumn).Scan(&digest))
	return digest
}

// acceptanceRowsText is the complete row snapshot of one org as plain text,
// so a mismatch names the row and column that moved.
func acceptanceRowsText(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org string) string {
	t.Helper()
	var text string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT `+acceptanceRowsAgg+` FROM dimensional_components d WHERE d.org_id = $1::uuid`, org, "").Scan(&text))
	return text
}

// acceptanceBothOrgsRows is the complete row snapshot of both orgs.
type acceptanceBothOrgsRows struct{ a, b string }

func (w *acceptanceWorld) bothOrgsRows(t *testing.T, ctx context.Context) acceptanceBothOrgsRows {
	t.Helper()
	return acceptanceBothOrgsRows{a: acceptanceRowsText(t, ctx, w.pool, w.orgA), b: acceptanceRowsText(t, ctx, w.pool, w.orgB)}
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

func (w *acceptanceWorld) moneySnapshot(t *testing.T, ctx context.Context) acceptanceMoney {
	t.Helper()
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

// requireLegacySharedRequestIntact reads the shared request's legacy money
// through the store's own readers — the receipt (GetRequestDetail, under the
// org-wide-metadata decision an operator holds) and the wallet view whose
// newest row is that request's charge (GetCreditsLedgerView) — and pins it
// to the seeded literals. An in-place overwrite or a second settlement keyed
// on the same request fails here even when a row count would not move.
func (w *acceptanceWorld) requireLegacySharedRequestIntact(t *testing.T, ctx context.Context) {
	t.Helper()
	ctx = WithRequestPayloadAccess(ctx, RequestPayloadAccess{OrgWideMetadata: true})
	requestID := w.ids.request(acceptanceSharedRequestEvent)
	d, err := w.stand.store.GetRequestDetail(ctx, w.orgA, requestID)
	require.NoError(t, err, "the shared request's legacy receipt must read back")
	require.Equal(t, requestID, d.RequestID)
	require.Equal(t, w.orgA, d.OrgID)
	require.Equal(t, "m-smart", d.ModelUsed)
	require.Equal(t, 200, d.StatusCode)
	require.EqualValues(t, 42, d.DurationMs)
	require.EqualValues(t, 10, d.TokensIn)
	require.EqualValues(t, 20, d.TokensOut)
	require.InDelta(t, acceptanceSharedReceiptUSD, d.CostUSD, 0, "the receipt's cost is the seeded 0.015 USD")

	view, err := w.stand.store.GetCreditsLedgerView(ctx, w.orgA, 10)
	require.NoError(t, err)
	require.NotNil(t, view.Wallet)
	require.Equal(t, acceptanceSharedBalance, view.Wallet.BalanceCents, "the wallet still carries the shared charge exactly once")
	require.EqualValues(t, 3, view.TransactionCount, "topup, prior usage, shared-request charge: nothing else settled")
	require.Equal(t, acceptanceSharedBalance, view.LedgerSumCents)
	require.NotNil(t, view.LedgerConsistent)
	require.True(t, *view.LedgerConsistent)
	require.Len(t, view.Transactions, 3)
	newest := view.Transactions[0]
	require.Equal(t, "usage", newest.Type)
	require.Equal(t, acceptanceSharedChargeCents, newest.AmountCents)
	require.Equal(t, acceptanceSharedBalance, newest.BalanceAfter)
	require.NotNil(t, newest.RequestID)
	require.Equal(t, requestID, *newest.RequestID, "the trail's newest row is the shared request's charge")
}

// requireMoneyUnchanged: every monetary row digest and SpendToday equal the
// world's snapshot, and the shared request's legacy reads equal their
// literals.
func (w *acceptanceWorld) requireMoneyUnchanged(t *testing.T, ctx context.Context) {
	t.Helper()
	requireAcceptanceMoneyUnchanged(t, w.money, w.moneySnapshot(t, ctx))
	w.requireLegacySharedRequestIntact(t, ctx)
}

// requireOracleDetectsEdit applies one raw in-place edit to org A's ledger
// and checks that exactly the named table's digest moved.
func requireOracleDetectsEdit(t *testing.T, w *acceptanceWorld, table, sql string) {
	t.Helper()
	ctx := context.Background()
	before := w.moneySnapshot(t, ctx).a.digests()
	_, err := w.pool.Exec(ctx, sql, w.orgA)
	require.NoError(t, err)
	after := w.moneySnapshot(t, ctx).a.digests()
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

// acceptanceProvenance is every stored carrier column of one row beyond its
// identity, read as literal text: canonical decimal texts, the instants'
// true Unix second and nanosecond fraction, and the coverage array as text.
type acceptanceProvenance struct {
	requestID, taskID, meter, unit string
	quantity, lower, upper         *string
	sourceKind, sourceRef, method  string
	formula, factorVersion         string
	eventSec, effectiveSec         string
	eventNanos, effectiveNanos     int32
	boundary, allocationBasis      string
	precision, lifecycle           string
	correctsComponentID            string
	correctsEventID                *string
	coverage                       string
}

// acceptanceProvenanceSelect reads one row's provenance by its full
// identity inside the org scope.
const acceptanceProvenanceSelect = `SELECT request_id, task_id, meter, unit, quantity_text, bounds_lower_text, bounds_upper_text,
	source_kind, source_ref, method, formula, factor_version,
	event_time_unix::text, event_time_nanos, effective_time_unix::text, effective_time_nanos,
	boundary, allocation_basis, precision_kind, lifecycle, corrects_component_id, corrects_event_id, coverage_meters::text
	FROM dimensional_components
	WHERE org_id = $1::uuid AND tenant_id = $2 AND event_id = $3 AND component_id = $4`

func (w *acceptanceWorld) provenance(t *testing.T, ctx context.Context, org, tenant, event, comp string) acceptanceProvenance {
	t.Helper()
	var p acceptanceProvenance
	require.NoError(t, w.pool.QueryRow(ctx, acceptanceProvenanceSelect, org, tenant, event, comp).Scan(
		&p.requestID, &p.taskID, &p.meter, &p.unit, &p.quantity, &p.lower, &p.upper,
		&p.sourceKind, &p.sourceRef, &p.method, &p.formula, &p.factorVersion,
		&p.eventSec, &p.eventNanos, &p.effectiveSec, &p.effectiveNanos,
		&p.boundary, &p.allocationBasis, &p.precision, &p.lifecycle, &p.correctsComponentID, &p.correctsEventID, &p.coverage))
	return p
}

type acceptanceProvenancePin struct {
	event, comp string
	want        acceptanceProvenance
}

// acceptanceProvenancePins are the literal stored carriers of the
// representative rows — exact, internal, estimated, unknown and corrected —
// fixed here before any store call. Seconds are the hand-converted Unix
// second of the fixture's 2026-11-30 instants (09:00, 09:15); the fraction
// is the fixture's single nanosecond.
func acceptanceProvenancePins(ids acceptanceIDs) []acceptanceProvenancePin {
	return []acceptanceProvenancePin{
		{event: "1001", comp: "cost.usd", want: acceptanceProvenance{
			requestID: ids.request("1001"), meter: "usage.cost", unit: "USD", quantity: ptrString("0.02"),
			sourceKind: "gateway", sourceRef: "provider-usage", method: "provider-report", factorVersion: "tariff-2026-11",
			eventSec: "1796029200", eventNanos: 1, effectiveSec: "1796029200", effectiveNanos: 1,
			boundary: "measurement", precision: "exact", lifecycle: "provisional", coverage: "{}"}},
		{event: "1001", comp: "credits", want: acceptanceProvenance{
			requestID: ids.request("1001"), meter: "usage.credits", unit: "credits", quantity: ptrString("3"),
			sourceKind: "internal", sourceRef: "wallet-settlement", method: "internal-meter", factorVersion: "ledger-v1",
			eventSec: "1796029200", eventNanos: 1, effectiveSec: "1796029200", effectiveNanos: 1,
			boundary: "measurement", precision: "exact", lifecycle: "provisional", coverage: "{}"}},
		{event: "1001", comp: "energy.wh", want: acceptanceProvenance{
			requestID: ids.request("1001"), meter: "energy.grid", unit: "Wh", lower: ptrString("0.4"), upper: ptrString("0.6"),
			sourceKind: "estimate", sourceRef: "cpu-seconds", method: "allocation-share", formula: "cpu_seconds*0.8", factorVersion: "ef-v4",
			eventSec: "1796029200", eventNanos: 1, effectiveSec: "1796029200", effectiveNanos: 1,
			boundary: "allocation", allocationBasis: "cpu-seconds", precision: "estimated", lifecycle: "provisional", coverage: "{}"}},
		{event: "1001", comp: "co2e", want: acceptanceProvenance{
			requestID: ids.request("1001"), meter: "emissions.co2e", unit: "gCO2e",
			sourceKind: "estimate", sourceRef: "grid-mix", method: "factor-lookup",
			eventSec: "1796029200", eventNanos: 1, effectiveSec: "1796029200", effectiveNanos: 1,
			boundary: "allocation", precision: "unknown", lifecycle: "provisional", coverage: "{}"}},
		{event: "1003", comp: "cost.usd.v2", want: acceptanceProvenance{
			requestID: ids.request("1003"), meter: "usage.cost", unit: "USD", quantity: ptrString("0.075"),
			sourceKind: "gateway", sourceRef: "provider-usage", method: "provider-report", factorVersion: "tariff-2026-11",
			eventSec: "1796030100", eventNanos: 1, effectiveSec: "1796030100", effectiveNanos: 1,
			boundary: "measurement", precision: "exact", lifecycle: "corrected",
			correctsComponentID: ids.comp("cost.usd.chain"), correctsEventID: ptrString(ids.event("1002")), coverage: "{usage.cost}"}},
	}
}

// requireProvenancePinned is the independent raw-SQL oracle for what the
// first admission stored: a valid but wrong provenance written consistently
// on admission and replay fails here, not only a later drift.
func (w *acceptanceWorld) requireProvenancePinned(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, p := range acceptanceProvenancePins(w.ids) {
		got := w.provenance(t, ctx, w.orgA, w.ids.tenant(), w.ids.event(p.event), w.ids.comp(p.comp))
		require.Equal(t, p.want, got, "%s/%s must store its provenance literally", p.event, p.comp)
	}
}

// acceptanceReadBack is the provenance a store read must return for one
// row, as the contract's fields with instants rendered as RFC3339Nano text,
// so the literal does not depend on time.Time internals.
type acceptanceReadBack struct {
	requestID, taskID, meter, unit, quantity        string
	lower, upper                                    string
	sourceKind, sourceRef, method                   string
	formula, factorVersion                          string
	eventTime, effectiveTime                        string
	boundary, allocationBasis, precision, lifecycle string
	corrects                                        string
	coverage                                        []string
}

func acceptanceReadBackOf(c dimensions.Component) acceptanceReadBack {
	r := acceptanceReadBack{
		requestID: c.RequestID, taskID: c.TaskID, meter: c.Meter, unit: c.Unit,
		sourceKind: c.SourceKind, sourceRef: c.SourceRef, method: c.Method, formula: c.Formula, factorVersion: c.FactorVersion,
		eventTime: c.EventTime.Format(time.RFC3339Nano), effectiveTime: c.EffectiveTime.Format(time.RFC3339Nano),
		boundary: string(c.Boundary), allocationBasis: c.AllocationBasis, precision: string(c.Precision), lifecycle: string(c.Lifecycle),
		corrects: c.CorrectsComponentID, coverage: c.CoverageMeters,
	}
	if c.Quantity != nil {
		r.quantity = c.Quantity.String()
	}
	if c.Bounds != nil {
		if c.Bounds.Lower != nil {
			r.lower = c.Bounds.Lower.String()
		}
		if c.Bounds.Upper != nil {
			r.upper = c.Bounds.Upper.String()
		}
	}
	return r
}

type acceptanceReadBackPin struct {
	event, comp string
	want        acceptanceReadBack
}

// acceptanceReadBackPins are the same representative rows as
// acceptanceProvenancePins, as the contract must read them back.
func acceptanceReadBackPins(ids acceptanceIDs) []acceptanceReadBackPin {
	return []acceptanceReadBackPin{
		{event: "1001", comp: "cost.usd", want: acceptanceReadBack{
			requestID: ids.request("1001"), meter: "usage.cost", unit: "USD", quantity: "0.02",
			sourceKind: "gateway", sourceRef: "provider-usage", method: "provider-report", factorVersion: "tariff-2026-11",
			eventTime: "2026-11-30T09:00:00.000000001Z", effectiveTime: "2026-11-30T09:00:00.000000001Z",
			boundary: "measurement", precision: "exact", lifecycle: "provisional"}},
		{event: "1001", comp: "energy.wh", want: acceptanceReadBack{
			requestID: ids.request("1001"), meter: "energy.grid", unit: "Wh", lower: "0.4", upper: "0.6",
			sourceKind: "estimate", sourceRef: "cpu-seconds", method: "allocation-share", formula: "cpu_seconds*0.8", factorVersion: "ef-v4",
			eventTime: "2026-11-30T09:00:00.000000001Z", effectiveTime: "2026-11-30T09:00:00.000000001Z",
			boundary: "allocation", allocationBasis: "cpu-seconds", precision: "estimated", lifecycle: "provisional"}},
		{event: "1001", comp: "co2e", want: acceptanceReadBack{
			requestID: ids.request("1001"), meter: "emissions.co2e", unit: "gCO2e",
			sourceKind: "estimate", sourceRef: "grid-mix", method: "factor-lookup",
			eventTime: "2026-11-30T09:00:00.000000001Z", effectiveTime: "2026-11-30T09:00:00.000000001Z",
			boundary: "allocation", precision: "unknown", lifecycle: "provisional"}},
		{event: "1003", comp: "cost.usd.v2", want: acceptanceReadBack{
			requestID: ids.request("1003"), meter: "usage.cost", unit: "USD", quantity: "0.075",
			sourceKind: "gateway", sourceRef: "provider-usage", method: "provider-report", factorVersion: "tariff-2026-11",
			eventTime: "2026-11-30T09:15:00.000000001Z", effectiveTime: "2026-11-30T09:15:00.000000001Z",
			boundary: "measurement", precision: "exact", lifecycle: "corrected",
			corrects: ids.comp("cost.usd.chain"), coverage: []string{"usage.cost"}}},
	}
}

// requireStoreReadBackPinned reads the primary tenant back through the store
// under test and pins each representative row's provenance to its literal.
// Row counts are requireStoreReadsScoped's oracle; a fresh admission or a
// correction legitimately adds rows beside the pinned ones.
func (w *acceptanceWorld) requireStoreReadBackPinned(t *testing.T, ctx context.Context) {
	t.Helper()
	rows, total, err := w.stand.store.ListDimensionalComponents(ctx, w.orgA, w.ids.tenant(), DimensionalComponentFilters{})
	require.NoError(t, err)
	require.Len(t, rows, int(total), "the tenant's rows fit one page")
	byKey := make(map[string]dimensions.Component, len(rows))
	for _, c := range rows {
		byKey[c.EventID+"/"+c.ComponentID] = c
	}
	for _, p := range acceptanceReadBackPins(w.ids) {
		c, ok := byKey[w.ids.event(p.event)+"/"+w.ids.comp(p.comp)]
		require.True(t, ok, "%s/%s must read back", p.event, p.comp)
		require.Equal(t, p.want, acceptanceReadBackOf(c), "%s/%s must read back with its stored provenance", p.event, p.comp)
	}
}

func (w *acceptanceWorld) requirePersistedExact(t *testing.T, ctx context.Context) {
	t.Helper()
	require.EqualValues(t, 8, dimensionalCount(t, ctx, w.pool, w.orgA, w.ids.tenant()), "org A primary tenant: five loose rows plus the three-link chain")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, w.pool, w.orgA, w.ids.tenant2()))
	require.EqualValues(t, 1, dimensionalCount(t, ctx, w.pool, w.orgB, w.ids.tenant()))
	w.requireQuantities(t, ctx)
	w.requireLineage(t, ctx)
	w.requireProvenancePinned(t, ctx)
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

// assertProvenanceReplayRefused replays the estimate with one provenance
// value changed to another VALID one — its formula, its factor version,
// then its method. None may dedup or update: each is the typed conflict
// naming the field, and nothing is stored.
func (w *acceptanceWorld) assertProvenanceReplayRefused(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	before := w.rowsDigest(t, ctx, w.orgA)
	estimate := 2
	for _, change := range []struct {
		field string
		apply func(*dimensions.Component)
	}{
		{"formula", func(c *dimensions.Component) { c.Formula = "cpu_seconds*0.9" }},
		{"factor_version", func(c *dimensions.Component) { c.FactorVersion = "ef-v5" }},
		{"method", func(c *dimensions.Component) { c.Method = "allocation-share-v2" }},
	} {
		replay := append([]dimensions.Component{}, w.alpha...)
		change.apply(&replay[estimate])
		err := w.stand.store.StoreDimensionalComponents(ctx, w.orgA, replay)
		var conflict *DimensionalReplayConflictError
		require.ErrorAs(t, err, &conflict, "a replay carrying another valid %s must be the typed conflict", change.field)
		require.Equal(t, change.field, conflict.Field)
		require.Equal(t, w.ids.event("1001"), conflict.EventID)
		require.Equal(t, w.ids.comp("energy.wh"), conflict.ComponentID)
	}
	require.Equal(t, before, w.rowsDigest(t, ctx, w.orgA), "no provenance-changing replay stores")
	w.requireProvenancePinned(t, ctx)
}

// acceptanceLostRows is the literal primary-tenant state after the lost
// admissions: the row count per org and the exact usage.cost sum per org at
// the operands' scale.
type acceptanceLostRows struct {
	rowsA, rowsB int64
	sumA, sumB   string
}

// assertResponseLossReplayedThroughFreshStore admits one fresh batch per
// org (0.21 and 1.75) through an isolated stand whose commits succeed but
// whose verdicts never reach the caller. The privileged oracle then proves
// both writes committed although the caller got no success, a fresh store
// replays both batches, and the complete row snapshots of both orgs — every
// column of every row — must not move.
func (w *acceptanceWorld) assertResponseLossReplayedThroughFreshStore(t *testing.T, want acceptanceLostRows) {
	t.Helper()
	ctx := context.Background()
	var prevOrgATotal int64
	require.NoError(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_components WHERE org_id = $1`, w.orgA).Scan(&prevOrgATotal))
	w.stand.pool.Close()
	w.stand = openLostVerdictStand(t, w.appRole)
	if w.appRole {
		// Prove the faulted stand itself runs under yabanin_app + RLS before
		// admitting any lost-verdict write.
		w.requireAppRolePosture(t, ctx, prevOrgATotal)
	}
	batches := []struct {
		org   string
		batch []dimensions.Component
	}{
		{w.orgA, w.freshDelivery(t, "4001", "0.21")},
		{w.orgB, w.freshBetaDelivery(t, "4001", "1.75")},
	}
	for _, b := range batches {
		err := w.stand.store.StoreDimensionalComponents(ctx, b.org, b.batch)
		require.ErrorIs(t, err, errAcceptanceResponseLost, "the caller must not learn the verdict of the committed admission")
	}

	primary, cost := w.ids.tenant(), w.ids.comp("cost.usd")
	require.Equal(t, want.rowsA, dimensionalCount(t, ctx, w.pool, w.orgA, primary), "org A's admission committed although its caller never learned it")
	require.Equal(t, want.rowsB, dimensionalCount(t, ctx, w.pool, w.orgB, primary), "org B's admission committed although its caller never learned it")
	require.Equal(t, "0.21", w.mustQuantity(t, ctx, w.orgA, primary, w.ids.event("4001"), cost))
	require.Equal(t, "1.75", w.mustQuantity(t, ctx, w.orgB, primary, w.ids.event("4001"), cost))
	require.Equal(t, want.sumA, w.exactCostSum(t, ctx, w.orgA, primary), "org A exact usage.cost after the lost admission")
	require.Equal(t, want.sumB, w.exactCostSum(t, ctx, w.orgB, primary), "org B exact usage.cost after the lost admission")
	committed := w.bothOrgsRows(t, ctx)

	w.restart(t)
	for _, b := range batches {
		require.NoError(t, w.stand.store.StoreDimensionalComponents(ctx, b.org, b.batch), "the replay after the lost verdict must dedup through the fresh store")
	}
	require.Equal(t, committed, w.bothOrgsRows(t, ctx), "the replay after the lost verdict must not move a row in either org")

	err := w.stand.store.StoreDimensionalComponents(ctx, w.orgA, w.freshDelivery(t, "4001", "0.22"))
	var conflict *DimensionalReplayConflictError
	require.ErrorAs(t, err, &conflict, "an altered redelivery after the lost verdict is a conflict, never an update")
	require.Equal(t, "quantity", conflict.Field)
	require.Equal(t, committed, w.bothOrgsRows(t, ctx), "the refused redelivery must not move a row in either org")
}

// requireAppRolePosture proves the stand really runs as yabanin_app with the
// org policy live: unbound, the session sees no dimensional row at all;
// bound to org A, it sees exactly orgARows rows without any org predicate,
// while org B's stay invisible. Without this the application-role case could
// pass as an unprivileged-looking superuser run.
func (w *acceptanceWorld) requireAppRolePosture(t *testing.T, ctx context.Context, orgARows int64) {
	t.Helper()
	conn, err := w.stand.pool.Acquire(ctx)
	require.NoError(t, err)
	defer func() {
		_, _ = conn.Exec(ctx, "SELECT set_config('app.current_org', '', false)")
		conn.Release()
	}()
	var user string
	require.NoError(t, conn.QueryRow(ctx, "SELECT current_user").Scan(&user))
	require.Equal(t, regionrouter.AppRole, user, "the store under test must run as the application role")
	var seen int64
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM dimensional_components`).Scan(&seen))
	require.Zero(t, seen, "an unbound application-role session must see no dimensional row (fail closed)")
	_, err = conn.Exec(ctx, "SELECT set_config('app.current_org', $1, false)", w.orgA)
	require.NoError(t, err)
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM dimensional_components`).Scan(&seen))
	require.Equal(t, orgARows, seen, "bound to org A the session sees exactly org A's rows and not org B's")
}

// indexedVerdict binds each concurrent result back to its input delivery slot.
type indexedVerdict struct {
	index int
	err   error
}

// concurrentDelivery is one set of deliveries released together through a
// start barrier; done carries one indexed verdict per delivery.
type concurrentDelivery struct{ done chan indexedVerdict }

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
	d := concurrentDelivery{done: make(chan indexedVerdict, len(batches))}
	for idx, batch := range batches {
		go func(i int, b []dimensions.Component) {
			ready <- struct{}{}
			<-start
			d.done <- indexedVerdict{index: i, err: w.stand.store.StoreDimensionalComponents(ctx, w.orgA, b)}
		}(idx, batch)
	}
	for range batches {
		<-ready
	}
	close(start)
	return d
}

// verdicts drains every worker's verdict ordered by input batch index; a
// delivery that never returns fails the case at the context deadline.
func (d concurrentDelivery) verdicts(t *testing.T, ctx context.Context) []error {
	t.Helper()
	out := make([]error, cap(d.done))
	for collected := 0; collected < cap(d.done); collected++ {
		select {
		case v := <-d.done:
			out[v.index] = v.err
		case <-ctx.Done():
			require.FailNow(t, "a delivery never returned before the case deadline",
				"%d of %d verdicts collected: %v", collected, cap(d.done), ctx.Err())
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
	world.requireStoreReadBackPinned(t, ctx)
	world.assertProvenanceReplayRefused(t)
	world.requireMoneyUnchanged(t, ctx)
}

func TestDimensionalAcceptance_ReplayAndConflictAcrossRestart(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)
	rowsBefore := world.rowsDigest(t, ctx, world.orgA)
	world.requireMoneyUnchanged(t, ctx)

	world.assertExactReplayDedups(t)
	world.assertConflictingReplayRefused(t)
	world.requireMoneyUnchanged(t, ctx)

	world.restart(t)

	world.assertExactReplayDedups(t)
	world.assertConflictingReplayRefused(t)
	world.requireStoreReadsScoped(t, ctx)
	world.requireStoreReadBackPinned(t, ctx)
	require.Equal(t, rowsBefore, world.rowsDigest(t, ctx, world.orgA), "no replay before or after the restart changed a row")
	world.requireMoneyUnchanged(t, ctx)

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
	world.requireMoneyUnchanged(t, ctx)
}

// Phase 1 proves concurrency rather than assuming it: the first admission is
// held uncommitted while six duplicates are released through a start barrier,
// and the reach-proof shows every one queued on the held transaction before
// the commit. Phase 2 redelivers the committed identity after a restart;
// the response-loss case below is the one that withholds a verdict.
func TestDimensionalAcceptance_ConcurrentDuplicateDeliveryAndCommittedRedelivery(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	defer cancel()
	world.deliverAll(t)
	fresh := world.freshDelivery(t, "3001", "0.44")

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
	world.requireMoneyUnchanged(t, ctx)

	committed := world.bothOrgsRows(t, ctx)
	world.restart(t)
	for _, err := range world.launchConcurrently(ctx, repeatBatch(fresh, acceptanceWorkers)).verdicts(t, ctx) {
		require.NoError(t, err, "a redelivered committed identity dedups")
	}
	world.requireDuplicateState(t)
	require.Equal(t, committed, world.bothOrgsRows(t, ctx), "the post-restart redelivery moves no row in either org")
	world.requireMoneyUnchanged(t, ctx)

	altered := world.freshDelivery(t, "3001", "0.45")
	mixed := world.launchConcurrently(ctx, append(repeatBatch(fresh, 3), repeatBatch(altered, 3)...))
	requireMixedVerdicts(t, mixed.verdicts(t, ctx), 3)
	require.Equal(t, committed, world.bothOrgsRows(t, ctx), "neither verdict writes")
	world.requireMoneyUnchanged(t, ctx)
}

// acceptanceLostFixtureRows is the lost-admission state of the bare fixture:
// org A 0.345 + 0.21 = 0.555 and org B 1.25 + 1.75 = 3, both by hand.
var acceptanceLostFixtureRows = acceptanceLostRows{rowsA: 9, rowsB: 2, sumA: "0.555", sumB: "3.00"}

// TestDimensionalAcceptance_ResponseLossAfterCommitReplaysThroughFreshStore
// is the restart-between-durable-write-and-acknowledgement case: the store
// commits, the caller receives an error instead of success and cannot know
// the outcome, and the same payload is then redelivered to a fresh store.
// The lost verdict is the only simulated boundary; the commit, the rows and
// the replay are real. The replay must dedup and leave both orgs' complete
// row snapshots byte-identical.
func TestDimensionalAcceptance_ResponseLossAfterCommitReplaysThroughFreshStore(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)
	world.requirePersistedExact(t, ctx)

	world.assertResponseLossReplayedThroughFreshStore(t, acceptanceLostFixtureRows)
	world.requireStoreReadBackPinned(t, ctx)
	world.requireMoneyUnchanged(t, ctx)
}

// requireMixedVerdicts pins each delivery slot's outcome: slots [0, n) are
// exact payloads that must dedup, and slots [n, 2n) are altered payloads that
// must return the typed quantity replay conflict.
func requireMixedVerdicts(t *testing.T, verdicts []error, n int) {
	t.Helper()
	require.Len(t, verdicts, 2*n)
	for i := 0; i < n; i++ {
		require.NoError(t, verdicts[i], "exact payload slot %d must dedup", i)
	}
	for i := n; i < 2*n; i++ {
		var conflict *DimensionalReplayConflictError
		require.ErrorAs(t, verdicts[i], &conflict, "altered payload slot %d must return typed conflict", i)
		require.Equal(t, "quantity", conflict.Field, "altered payload slot %d conflict field", i)
	}
}

func TestDimensionalAcceptance_CorrectionDenialsHaveZeroEffect(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)
	ctx := context.Background()
	world.deliverAll(t)

	for _, d := range acceptanceDenials {
		t.Run(d.id, func(t *testing.T) {
			world.assertCorrectionDenied(t, ctx, d)
		})
	}
}

// assertCorrectionDenied delivers one unresolvable correction and proves,
// per denial, the typed reason, that neither org's rows moved, and that the
// money — including the shared request's legacy receipt — is untouched.
func (w *acceptanceWorld) assertCorrectionDenied(t *testing.T, ctx context.Context, d acceptanceDenial) {
	t.Helper()
	c := w.correction(t, d.event, d.meter, d.corrects, "0.09")
	org := w.orgA
	if d.orgB {
		org = w.orgB
	}
	if d.tenant2 {
		c.TenantID = w.ids.tenant2()
	}
	beforeA, beforeB := w.rowsDigest(t, ctx, w.orgA), w.rowsDigest(t, ctx, w.orgB)

	err := w.stand.store.StoreDimensionalComponents(ctx, org, []dimensions.Component{c})

	require.Equal(t, beforeA, w.rowsDigest(t, ctx, w.orgA), "the denied correction changed nothing in org A")
	require.Equal(t, beforeB, w.rowsDigest(t, ctx, w.orgB), "the denied correction changed nothing in org B")
	var target *DimensionalCorrectionTargetError
	require.Error(t, err)
	require.ErrorAs(t, err, &target)
	require.Equal(t, d.want, target.Reason)
	require.Equal(t, d.matches, target.Matches)
	require.Equal(t, w.ids.comp(d.corrects), target.CorrectsComponentID)
	w.requireMoneyUnchanged(t, ctx)
}

// TestDimensionalAcceptance_AppRoleStorePathAdmitsReadsBackAndDeniesScoped
// runs the store itself as yabanin_app: every write, lineage bind, read and
// denial the store issues is subject to RLS, not only a separate downgraded
// SQL probe. The privileged oracle keeps the statement-predicate controls
// independent of anything RLS could hide.
func TestDimensionalAcceptance_AppRoleStorePathAdmitsReadsBackAndDeniesScoped(t *testing.T) {
	world := newAppRoleAcceptanceWorld(t)
	ctx := context.Background()
	alpha := append(append([]dimensions.Component{}, world.alpha...), world.alpha2...)
	require.NoError(t, world.stand.store.StoreDimensionalComponents(ctx, world.orgA, alpha), "the application-role store must admit the fixture")
	require.NoError(t, world.stand.store.StoreDimensionalComponents(ctx, world.orgB, world.beta), "the application-role store must admit org B's fixture")
	world.requireAppRolePosture(t, ctx, 9) // eight primary rows, the sibling tenant's, none of org B's
	world.requirePersistedExact(t, ctx)
	world.requireStoreReadsScoped(t, ctx)
	world.requireStoreReadBackPinned(t, ctx)
	world.assertProvenanceReplayRefused(t)
	world.requireMoneyUnchanged(t, ctx)

	// A resolvable correction binds through an UPDATE under the policy's
	// WITH CHECK: admitted and recorded exactly as the superuser path does.
	world.storeBatch(t, ctx, world.orgA, []dimensions.Component{world.correction(t, "3011", "usage.cost", "cost.usd.v3", "0.09")})
	require.Equal(t, world.ids.event("1004"), world.mustBoundEvent(t, ctx, world.ids.comp("cost.usd.v9")), "the application-role admission binds the predecessor's event")
	require.EqualValues(t, 9, dimensionalCount(t, ctx, world.pool, world.orgA, world.ids.tenant()))
	world.assertCrossTenantDenied(t)
	world.requireMoneyUnchanged(t, ctx)

	for _, d := range acceptanceDenials {
		t.Run(d.id, func(t *testing.T) {
			world.assertCorrectionDenied(t, ctx, d)
		})
	}

	world.restart(t)
	world.requireAppRolePosture(t, ctx, 10) // plus the admitted correction
	world.requireStoreReadBackPinned(t, ctx)
	before := world.bothOrgsRows(t, ctx)
	world.deliverAll(t)
	require.Equal(t, before, world.bothOrgsRows(t, ctx), "the exact replay through the fresh application-role store changes no row")
	world.assertConflictingReplayRefused(t)
	// With the admitted 0.09 correction: org A 0.345 + 0.09 + 0.21 = 0.645 by hand.
	world.assertResponseLossReplayedThroughFreshStore(t, acceptanceLostRows{rowsA: 10, rowsB: 2, sumA: "0.645", sumB: "3.00"})
	world.requireMoneyUnchanged(t, ctx)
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
	world.requireMoneyUnchanged(t, ctx)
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
	world.requireMoneyUnchanged(t, ctx)

	// The successor's own binding is intact: its replay still dedups.
	world.storeBatch(t, ctx, world.orgA, c2)
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the bound successor's replay changes nothing")
	world.requireMoneyUnchanged(t, ctx)

	// Once the binding is recorded again the same replay deduplicates.
	world.setBinding(t, ctx, world.ids.comp("cost.usd.v2"), ptrString(world.ids.event("1002")))
	world.storeBatch(t, ctx, world.orgA, c1)
	world.requireLineage(t, ctx)
	world.requireMoneyUnchanged(t, ctx)
}

// TestDimensionalAcceptance_MoneyOracleDetectsInPlaceLedgerEdit keeps the
// monetary oracle honest: an edit to an existing wallet, trail or request_log
// row — invisible to a balance read or a row count — must move that table's
// digest and only that one.
func TestDimensionalAcceptance_MoneyOracleDetectsInPlaceLedgerEdit(t *testing.T) {
	world := newMoneyAcceptanceWorld(t)

	requireOracleDetectsEdit(t, world, "credit_transactions",
		`UPDATE credit_transactions SET amount_cents = amount_cents - 1, balance_after = balance_after - 1,
			request_id = 'req-edited-' || id::text WHERE org_id = $1`)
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
			world.requireStoreReadBackPinned(t, ctx)
			world.assertExactReplayDedups(t)
			world.assertConflictingReplayRefused(t)
			world.assertProvenanceReplayRefused(t)
			world.assertCrossTenantDenied(t)
			world.assertResponseLossReplayedThroughFreshStore(t, acceptanceLostFixtureRows)
		})
	}
}

// TestAcceptancePermutation_EnumeratedWorlds pins hand-unranked worlds: the
// 64-bit suffix, the host organization (bit 16) and the delivery order
// (factorial digits of the seed modulo 120) for the reviewer seeds and edges.
func TestAcceptancePermutation_EnumeratedWorlds(t *testing.T) {
	cases := []struct {
		seed         int64
		suffix       string
		hostsSwapped bool
		order        []int
	}{
		{271, "p000000000000010f", false, []int{1, 2, 0, 4, 3}},
		{1543, "p0000000000000607", false, []int{4, 1, 0, 3, 2}},
		{65537, "p0000000000010001", true, []int{0, 3, 4, 2, 1}},
		{0, "p0000000000000000", false, []int{0, 1, 2, 3, 4}},
		{119, "p0000000000000077", false, []int{4, 3, 2, 1, 0}},
		{65536, "p0000000000010000", true, []int{0, 3, 4, 1, 2}},
		{-1, "pffffffffffffffff", true, []int{4, 3, 2, 1, 0}},
		{math.MaxInt64, "p7fffffffffffffff", true, []int{0, 2, 1, 4, 3}},
		{math.MinInt64, "p8000000000000000", false, []int{4, 2, 3, 0, 1}},
	}
	for _, tc := range cases {
		t.Run(strconv.FormatInt(tc.seed, 10), func(t *testing.T) {
			require.Equal(t, tc.suffix, acceptanceSuffix(tc.seed))
			require.Equal(t, tc.hostsSwapped, acceptanceHostsSwapped(tc.seed))
			require.Equal(t, tc.order, acceptanceOrder(tc.seed, acceptanceChainStart))
		})
	}
}

// TestAcceptancePermutation_ReviewerSeedsVaryHostsAndOrders keeps the three
// reviewer seeds meaningful: both host organizations appear and every seed
// delivers its own order, while the chain's rows stay outside the order.
func TestAcceptancePermutation_ReviewerSeedsVaryHostsAndOrders(t *testing.T) {
	hosts, orders, suffixes := map[bool]bool{}, map[string]bool{}, map[string]bool{}
	for _, seed := range []int64{271, 1543, 65537} {
		hosts[acceptanceHostsSwapped(seed)] = true
		suffixes[acceptanceSuffix(seed)] = true
		order := acceptanceOrder(seed, acceptanceChainStart)
		require.Len(t, order, acceptanceChainStart)
		seen := map[int]bool{}
		for _, index := range order {
			require.Less(t, index, acceptanceChainStart, "the chain's rows are never reordered")
			seen[index] = true
		}
		require.Len(t, seen, acceptanceChainStart, "every independent admission is delivered exactly once")
		orders[fmt.Sprint(order)] = true
	}
	require.Len(t, hosts, 2, "the reviewer seeds must place the primary tenant under both organizations")
	require.Len(t, orders, 3, "every reviewer seed must deliver its own order")
	require.Len(t, suffixes, 3)
	require.NotEqual(t, acceptanceSuffix(1), acceptanceSuffix(1<<32), "bits above the low 32 are part of the identity")
}
