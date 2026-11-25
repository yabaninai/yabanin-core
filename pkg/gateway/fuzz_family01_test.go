// GW-COV-FAM01 behavioral fuzz family.
//
// Two halves in ONE fuzz target:
//
//   - Registry replay: the seventeen frozen one-byte seeds 0x01..0x11 select
//     ADMIN-01..04, ADMIT-01..09, HOP-01..04. The CI fuzz-seed gate replays
//     exactly the seed corpus, so the expensive stands (testdb Postgres)
//     live only here, in fixed seeds, gated on Docker.
//
//     ADMIN-01..04  pkg/gateway/admin_create_user.go  (CLI happy/dup, flag+env
//     password arms, password-file arms, connectDB parse/ping)
//     ADMIT-01..09  pkg/gateway/admission.go          (resolution outage,
//     unknown/reject+event, fallback resolve, task/workload tag
//     validation, whitelist, team/agent budgets, workload cap,
//     token budget, fair shed, dead-context silence, guard deny +
//     projection rebuild, task default + spend skip + agent clean,
//     fair success + no-hint shed + chat event, cap env contract,
//     residency remap shapes + the RT-02 final gate)
//     HOP-01..04    pkg/gateway/agent_hop_budget.go   (hop guards, settle
//     oracles, §5 admission matrix off/shadow/enforce, dispatch-local
//     failures, wire read/translate arms, terminal commit ladder)
//     NATIVE-01     pkg/gateway/messages_native_toolgate.go (native
//     Messages JSON tool gate: byte identity, envelope tolerance,
//     denied/args-denied tool_use removal with the per-tool metric,
//     the all-denied stop repair and its non-string no-op, the
//     survivor rule, the absent-input empty-document guard)
//
//   - Generated contract: every other payload — the empty one included,
//     a real boundary whose expected behavior the ADMIN arm computes
//     independently (the empty bootstrap password must be refused) —
//     drives fam01Generated: three hermetic varying-input oracles that
//     derive their input purely from the payload, decide the expected
//     behavior independently of the implementation, and pin it with
//     literal expectations (see fam01Generated). The retained non-seed
//     seed "custard-model-42" keeps that half green under plain seed
//     replay.
//
// Generated-oracle mutation controls (each isolated mutant must fail its
// arm): M1 readAdminPassword drops its line-ending trim — ADMIN arm fails
// on trailing newlines; M2 the invalid-model event carries anything but the
// exact requested name — ADMIT arm fails; M3 the hop request body stops
// echoing the resolved target model — HOP arm fails.
//
// Structural caps reported to the record: the os.Exit arm of
// AddAdminCreateUserCommand (MarkFlagRequired failure) and the puddle
// MaxSize<1 arm of connectDB are unreachable in-process by design.
//
// Shared-fuzz-t contract: ONE *testing.T serves every case, so no helper
// here may register per-case t.Cleanup for state that later cases depend
// on (the reused untagged helpers that do — presetWorkloadLedger,
// newJudgeHopClient — only accumulate servers/ledger restores that are
// inert for later cases). Ledger and loop-budget state is released
// explicitly at the end of each arm that mutates it, and the generated
// arms own all of their state per call (local loop budget, local event
// observer, throwaway upstream server closed before returning), so a -fuzz
// campaign bounded by the installed 300s package/kind budget cannot leak
// into later iterations. No selector or gate policy is changed here.
package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/reireirei/yabanin/pkg/pipeline/llmjudge"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/requestid"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"github.com/reireirei/yabanin/pkg/upstream"
)

// FuzzGatewayFamily01 dispatches the eighteen frozen one-byte registry seeds
// 0x01..0x12 (ADMIN-01..04, ADMIT-01..09, HOP-01..04, NATIVE-01 in order)
// and routes
// every other payload — including the empty one — into the generated
// contract fam01Generated. The empty input is not skipped: the ADMIN arm
// independently expects the empty bootstrap password to be refused, and the
// ADMIT/HOP arms fold it to their constant fallback name. The retained seed
// "custard-model-42" is a non-seed accepted input: it proves the generated
// branch executes (and can fail) even under the CI fuzz-seed gate, which
// replays exactly the seed corpus.
var fam01Registry = map[byte]func(*testing.T){
	1: fam01Admin01, 2: fam01Admin02, 3: fam01Admin03, 4: fam01Admin04,
	5: fam01Admit01, 6: fam01Admit02, 7: fam01Admit03, 8: fam01Admit04,
	9: fam01Hop01, 10: fam01Hop02, 11: fam01Hop03,
	12: fam01Admit05, 13: fam01Admit06, 14: fam01Admit07,
	15: fam01Admit08, 16: fam01Admit09,
	17: fam01Hop04,
	18: fam01Native01,
}

func FuzzGatewayFamily01(f *testing.F) {
	for i := byte(1); i <= 18; i++ {
		f.Add([]byte{i})
	}
	f.Add([]byte("custard-model-42"))
	f.Add([]byte("custard-model-42\n"))
	f.Fuzz(func(t *testing.T, seed []byte) {
		if len(seed) == 1 {
			if run, ok := fam01Registry[seed[0]]; ok {
				run(t)
				return
			}
		}
		fam01Generated(t, seed)
	})
}

// --- shared fixtures -------------------------------------------------

// fam01CaptureEvents observes the sanitized event stream; the getter
// snapshots the events seen so far, restore re-enables the previous
// observer. Event emission is synchronous, so no locking is needed.
func fam01CaptureEvents(t *testing.T) (getter func() []*eventpub.Event, restore func()) {
	t.Helper()
	var got []*eventpub.Event
	rest := observeEvent(func(e *eventpub.Event) { got = append(got, e) })
	return func() []*eventpub.Event { return got }, rest
}

func fam01FindEvent(evs []*eventpub.Event, typ string) *eventpub.Event {
	for _, e := range evs {
		if e != nil && e.EventType == typ {
			return e
		}
	}
	return nil
}

// fam01CountEvents counts events of typ emitted for one request id, so a
// case can pin EXACTLY one completion instead of at-least-one.
func fam01CountEvents(evs []*eventpub.Event, typ, requestID string) int {
	n := 0
	for _, e := range evs {
		if e != nil && e.EventType == typ && e.RequestID == requestID {
			n++
		}
	}
	return n
}

// fam01FindEventFor selects the event of typ emitted for one request id,
// so field assertions inspect the exact matched completion, never the
// first event of that type.
func fam01FindEventFor(evs []*eventpub.Event, typ, requestID string) *eventpub.Event {
	for _, e := range evs {
		if e != nil && e.EventType == typ && e.RequestID == requestID {
			return e
		}
	}
	return nil
}

// fam01CLI builds a fresh cobra root with the admin command registered and
// both output streams captured. A fresh root per arm keeps flag state and
// MarkFlagRequired registration independent on the shared fuzz t.
func fam01CLI(t *testing.T) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errBuf bytes.Buffer
	root := &cobra.Command{Use: "yabanin", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errBuf)
	AddAdminCreateUserCommand(root)
	return root, &out, &errBuf
}

type fam01ErrReader struct{ msg string }

func (r fam01ErrReader) Read([]byte) (int, error) { return 0, errors.New(r.msg) }

// fam01ErrResolver models a registry outage: every checked lookup fails.
type fam01ErrResolver struct{}

func (fam01ErrResolver) Resolve(_ context.Context, _ string) resolver.ModelInfo {
	return resolver.ModelInfo{}
}

func (fam01ErrResolver) ResolveChecked(_ context.Context, _ string) (resolver.ModelInfo, error) {
	return resolver.ModelInfo{}, errors.New("registry unavailable")
}

// fam01SelectiveResolver answers only its known entries; unknown names
// resolve to the miss shape WITHOUT an error (the unknown-model path, not
// the 503 outage path). A zero miss keeps the legacy name-only shape;
// setting miss.Fallback marks the miss as a registry-declared unknown,
// which is what drives the reject/fallback policy arms of admissionCore.
type fam01SelectiveResolver struct {
	known map[string]resolver.ModelInfo
	miss  resolver.ModelInfo
}

func (r fam01SelectiveResolver) Resolve(_ context.Context, name string) resolver.ModelInfo {
	if info, ok := r.known[name]; ok {
		return info
	}
	return r.miss
}

func (r fam01SelectiveResolver) ResolveChecked(ctx context.Context, name string) (resolver.ModelInfo, error) {
	return r.Resolve(ctx, name), nil
}

// fam01OutageResolver answers known entries normally but fails the checked
// lookup for the names in outage — a registry degraded for exactly one
// model. It drives the remap re-resolution refusal: the primary candidate
// resolves, the remapped candidate's lookup fails, and admit() must deny
// instead of swapping to an unresolved target.
type fam01OutageResolver struct {
	known  map[string]resolver.ModelInfo
	outage map[string]bool
}

func (r fam01OutageResolver) Resolve(_ context.Context, name string) resolver.ModelInfo {
	return r.known[name]
}

func (r fam01OutageResolver) ResolveChecked(_ context.Context, name string) (resolver.ModelInfo, error) {
	if r.outage[name] {
		return resolver.ModelInfo{}, errors.New("registry unavailable for " + name)
	}
	return r.known[name], nil
}

// fam01SelectiveAccess answers its allow-table and denies everything else.
// It drives the admission/final-gate asymmetry: the admission whitelist
// checks the REQUESTED name (whitelistModel on a non-alias) while the
// RT-02 final gate re-checks the RESOLVED candidate, so a key allowed for
// "m" must not admit a renamed candidate it never saw.
type fam01SelectiveAccess struct{ allowed map[string]bool }

func (f fam01SelectiveAccess) Check(_ context.Context, _, _, model string) (bool, error) {
	return f.allowed[model], nil
}

// fam01CoreCtx drives admissionCore directly (no route stack, so the
// ingress auth middleware cannot strip the identity headers these arms
// stamp by hand) — for arms that need a hand-built context (principal,
// dead ctx) or want the resolved core result without upstream traffic.
func fam01CoreCtx(t *testing.T, gw *gateway, ctx context.Context, in admissionCoreInput, hdr map[string]string) (*httptest.ResponseRecorder, admissionCore, bool) {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/embeddings", strings.NewReader(`{}`))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	core, ok := gw.admissionCore(rec, req, gw.log, in)
	return rec, core, ok
}

func fam01RequireDocker(t *testing.T) {
	t.Helper()
	if !fuzzDockerUp() {
		t.Skip("Docker is not reachable: real-storage seeds step aside (fuzzDockerUp)")
	}
}

// fam01SeedOrg inserts an organization with the given §9 mode and,
// optionally, its wallet row (the org_credits capacity source). Skipping
// the wallet exercises the no-capacity-source denial.
func fam01SeedOrg(t *testing.T, pool *pgxpool.Pool, mode string, credits bool, balanceCents int64) string {
	t.Helper()
	org := uuid.NewString()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO organizations (id, name, slug, reservations_mode) VALUES ($1, $2, $3, $4)`,
		org, "fam01-"+org[:8], "fam01-"+org[:8], mode)
	require.NoError(t, err)
	if credits {
		_, err = pool.Exec(context.Background(),
			`INSERT INTO org_credits (org_id, balance_cents, remainder_micro_usd, reserved_micro_usd)
			 VALUES ($1, $2, 0, 0)`,
			org, balanceCents)
		require.NoError(t, err)
	}
	return org
}

// fam01Pricer prices every (provider, model) at 2 USD per 1M tokens;
// fam01EmptyPricer prices nothing (the unpriced-model denial).
type fam01Pricer struct{}

func (fam01Pricer) Lookup(_, _ string) (pricing.Price, bool) {
	return pricing.Price{InputPerM: 2, OutputPerM: 2}, true
}

type fam01EmptyPricer struct{}

func (fam01EmptyPricer) Lookup(_, _ string) (pricing.Price, bool) {
	return pricing.Price{}, false
}

// fam01AdmissionFor wires the §5 controller over the live pool with the
// deployment gate pinned at enforce: the ORGANIZATION row decides the
// effective mode (EffectiveMode clamps org intent to the global ceiling,
// so off/shadow/enforce orgs under a global enforce all behave as seeded).
func fam01AdmissionFor(pool *pgxpool.Pool, priced bool) *budget.Admission {
	var base pricing.Pricer = fam01Pricer{}
	if !priced {
		base = fam01EmptyPricer{}
	}
	store := budget.NewReservationStoreWithConfig(pool, nil, budget.ReservationConfig{
		DefaultGraceFloorCents: 0, // free capacity == balance
	})
	rates := budget.ScopedRateSource{
		Base:   budget.BaseRateSource{Pricer: base},
		Resale: budget.ResaleRateSource{Markup: pricing.NewMarkupPricer(pool, base, nil)},
	}
	return budget.NewAdmission(store, rates, nil, "fam01-replica-"+uuid.NewString()[:8],
		budget.ModeEnforce, reservationOrgLoader(pool), budget.DefaultAdmissionConfig())
}

// --- ADMIN-01: CLI happy path, duplicate refusal, stdin arm (Docker) ---

func fam01Admin01(t *testing.T) {
	t.Helper()
	fam01RequireDocker(t)
	pool := testdb.Postgres(t)
	store := adminstore.New(pool, slog.New(slog.DiscardHandler), nil)
	t.Setenv("YABANIN_PG_URI", pool.Config().ConnString())
	t.Setenv("YABANIN_GATEWAY_PG_URI", "")

	pw := rand.Text()
	rootEmail := "root-" + uuid.NewString()[:8] + "@fam01.example"
	opEmail := "op-" + uuid.NewString()[:8] + "@fam01.example"
	pwFile := filepath.Join(t.TempDir(), "pw")
	require.NoError(t, os.WriteFile(pwFile, []byte(pw), 0o600))
	t.Setenv("YABANIN_ADMIN_PASSWORD_FILE", pwFile)

	// The success output goes to process stdout (fmt.Printf), so the
	// oracle is the DATABASE row, not the captured cobra writer.
	root, _, _ := fam01CLI(t)
	root.SetArgs([]string{"admin", "create-user", "--email", rootEmail,
		"--display-name", "Fam01 Root", "--root"})
	require.NoError(t, root.Execute())

	u, err := store.GetAdminUserByEmailWithHash(context.Background(), rootEmail)
	require.NoError(t, err)
	require.NotEmpty(t, u.ID)
	require.Equal(t, "Fam01 Root", u.DisplayName)
	require.True(t, u.IsRoot)
	require.True(t, u.Active)
	require.NoError(t, adminauth.VerifyPassword(pw, u.PasswordHash), "the stored hash must verify the file password")
	require.Error(t, adminauth.VerifyPassword("wrong-password", u.PasswordHash), "a wrong password must not verify")

	// Duplicate bootstrap is refused.
	root2, _, _ := fam01CLI(t)
	root2.SetArgs([]string{"admin", "create-user", "--email", rootEmail})
	err = root2.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "already exists")

	// --password-stdin arm: the trimmed stdin secret becomes the hash.
	root3, _, _ := fam01CLI(t)
	root3.SetArgs([]string{"admin", "create-user", "--email", opEmail, "--password-stdin"})
	root3.SetIn(strings.NewReader("fam01-stdin-pw\n"))
	require.NoError(t, root3.Execute())

	u2, err := store.GetAdminUserByEmailWithHash(context.Background(), opEmail)
	require.NoError(t, err)
	require.False(t, u2.IsRoot, "without --root the operator is a normal admin")
	require.NoError(t, adminauth.VerifyPassword("fam01-stdin-pw", u2.PasswordHash))

	longEmail := "long-" + uuid.NewString()[:8] + "@fam01.example"
	root4, _, _ := fam01CLI(t)
	root4.SetArgs([]string{"admin", "create-user", "--email", longEmail, "--password-stdin"})
	root4.SetIn(strings.NewReader(strings.Repeat("p", 73) + "\n"))
	err = root4.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "hash password")
	var count int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT count(*) FROM admin_users WHERE email = $1`, longEmail).Scan(&count))
	require.Zero(t, count, "a rejected password must not create an admin row")

	_, err = pool.Exec(context.Background(), `CREATE OR REPLACE FUNCTION fam01_reject_admin_insert()
		RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'fam01 forced insert failure'; END; $$ LANGUAGE plpgsql`)
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), `CREATE TRIGGER fam01_reject_insert
		BEFORE INSERT ON admin_users FOR EACH ROW EXECUTE FUNCTION fam01_reject_admin_insert()`)
	require.NoError(t, err)
	defer func() {
		_, _ = pool.Exec(context.Background(), `DROP TRIGGER IF EXISTS fam01_reject_insert ON admin_users`)
		_, _ = pool.Exec(context.Background(), `DROP FUNCTION IF EXISTS fam01_reject_admin_insert()`)
	}()
	rejectEmail := "reject-" + uuid.NewString()[:8] + "@fam01.example"
	root5, _, _ := fam01CLI(t)
	root5.SetArgs([]string{"admin", "create-user", "--email", rejectEmail})
	err = root5.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "create admin user")
	require.Contains(t, err.Error(), "fam01 forced insert failure")
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT count(*) FROM admin_users WHERE email = $1`, rejectEmail).Scan(&count))
	require.Zero(t, count, "a failed INSERT must not persist an admin row")
	_, err = pool.Exec(context.Background(), `DROP TRIGGER fam01_reject_insert ON admin_users`)
	require.NoError(t, err)
	_, err = pool.Exec(context.Background(), `DROP FUNCTION fam01_reject_admin_insert()`)
	require.NoError(t, err)
}

// --- ADMIN-02: flag/env password and PG-env arms (no Docker) ----------

func fam01Admin02(t *testing.T) {
	t.Helper()
	// Missing --email: cobra's required-flag guard fires before RunE.
	root, _, _ := fam01CLI(t)
	root.SetArgs([]string{"admin", "create-user"})
	err := root.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), `required flag(s) "email" not set`)

	direct, _, _ := fam01CLI(t)
	command, _, err := direct.Find([]string{"admin", "create-user"})
	require.NoError(t, err)
	require.EqualError(t, command.RunE(command, nil), "--email is required")

	// Email without any password source.
	t.Setenv("YABANIN_ADMIN_PASSWORD_FILE", "")
	root2, _, _ := fam01CLI(t)
	root2.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example"})
	err = root2.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "password must be supplied with --password-stdin or YABANIN_ADMIN_PASSWORD_FILE")

	// Failing stdin reader.
	root3, _, _ := fam01CLI(t)
	root3.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example", "--password-stdin"})
	root3.SetIn(fam01ErrReader{"disk failure"})
	err = root3.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "read password from stdin")

	// Empty stdin password.
	root4, _, _ := fam01CLI(t)
	root4.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example", "--password-stdin"})
	root4.SetIn(strings.NewReader("\n"))
	err = root4.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "password from --password-stdin is empty")

	// Password ok but no PG URI configured.
	t.Setenv("YABANIN_PG_URI", "")
	t.Setenv("YABANIN_GATEWAY_PG_URI", "")
	root5, _, _ := fam01CLI(t)
	root5.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example", "--password-stdin"})
	root5.SetIn(strings.NewReader("some-password\n"))
	err = root5.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "YABANIN_PG_URI or YABANIN_GATEWAY_PG_URI environment variable is required")
}

// --- ADMIN-03: YABANIN_ADMIN_PASSWORD_FILE arms (no Docker) -----------

func fam01Admin03(t *testing.T) {
	t.Helper()
	// Unreadable/missing file.
	t.Setenv("YABANIN_ADMIN_PASSWORD_FILE", filepath.Join(t.TempDir(), "absent"))
	root, _, _ := fam01CLI(t)
	root.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example"})
	err := root.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "read YABANIN_ADMIN_PASSWORD_FILE")

	// Empty file.
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, []byte("\n"), 0o600))
	t.Setenv("YABANIN_ADMIN_PASSWORD_FILE", empty)
	root2, _, _ := fam01CLI(t)
	root2.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example"})
	err = root2.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "YABANIN_ADMIN_PASSWORD_FILE is empty")

	// Valid file, refused PG endpoint: the CLI wraps connectDB's ping
	// failure (port 1 is the canonical refused port; no Docker needed).
	full := filepath.Join(t.TempDir(), "full")
	require.NoError(t, os.WriteFile(full, []byte("pg-secret\n"), 0o600))
	t.Setenv("YABANIN_ADMIN_PASSWORD_FILE", full)
	t.Setenv("YABANIN_PG_URI", "postgres://127.0.0.1:1/fam01?sslmode=disable")
	t.Setenv("YABANIN_GATEWAY_PG_URI", "")
	root3, _, _ := fam01CLI(t)
	root3.SetArgs([]string{"admin", "create-user", "--email", "a@fam01.example"})
	err = root3.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "connect to database")
}

// --- ADMIN-04: connectDB parse and ping arms (no Docker) --------------

func fam01Admin04(t *testing.T) {
	t.Helper()
	_, err := connectDB("://missing-scheme")
	require.Error(t, err)
	require.Contains(t, err.Error(), "parse pg_uri")

	_, err = connectDB("postgres://127.0.0.1:1/fam01?sslmode=disable")
	require.Error(t, err)
	require.Contains(t, err.Error(), "ping database")
}

// --- ADMIT-01: resolution, tags, whitelist, residency ------------------

func fam01Admit01(t *testing.T) {
	t.Helper()
	const embBody = `{"model":"m","input":"x"}`

	// Registry outage → 503 model_registry_unavailable.
	gw, _, _ := newAdmissionMatrixGateway(t)
	gw.res = fam01ErrResolver{}
	rec := postMatrixRequest(t, gw, "/v1/embeddings", "application/json", embBody, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, "model_registry_unavailable", errorType(t, rec))

	// Unknown model + reject → 404 + request.invalid carrying the
	// REQUESTED model name.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	gw2.res = fam01SelectiveResolver{miss: resolver.ModelInfo{ModelName: "fam01-fb", Fallback: true}}
	gw2.unknownModelPolicy = "reject"
	events, restore := fam01CaptureEvents(t)
	rec2 := postMatrixRequest(t, gw2, "/v1/embeddings", "application/json", embBody, nil)
	require.Equal(t, http.StatusNotFound, rec2.Code, rec2.Body.String())
	require.Equal(t, "not_found_error", errorType(t, rec2))
	require.Contains(t, rec2.Body.String(), "model_not_found")
	ev := fam01FindEvent(events(), "request.invalid")
	require.NotNil(t, ev, "the unknown-model rejection must publish request.invalid")
	require.Equal(t, "m", ev.ModelRequested)
	require.Equal(t, int64(http.StatusNotFound), ev.StatusCode,
		"the refusal event carries the exact wire status for the typed refusal history")
	restore()

	// Unknown model + fallback → resolved core carries the fallback.
	gw3, _, _ := newAdmissionMatrixGateway(t)
	gw3.unknownModelPolicy = "fallback"
	gw3.res = resolver.NewResolver(unknownModelPool{}, "fb-model", 0, slog.Default())
	rec3, core3, ok3 := fam01CoreCtx(t, gw3, context.Background(), admissionCoreInput{Model: "m"}, nil)
	require.True(t, ok3)
	require.Empty(t, rec3.Body.String(), "admissionCore itself writes nothing on success")
	require.Equal(t, "fb-model", core3.Info.ModelName, "the unknown model resolves to the fallback")

	// Malformed task tag → 400 invalid_task_id.
	gw4, _, _ := newAdmissionMatrixGateway(t)
	rec4 := postMatrixRequest(t, gw4, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Yabanin-Task": "bad id"})
	require.Equal(t, http.StatusBadRequest, rec4.Code, rec4.Body.String())
	require.Equal(t, "invalid_task_id", errorType(t, rec4))

	// Malformed workload key → 400 invalid_workload_id.
	gw5, _, _ := newAdmissionMatrixGateway(t)
	rec5 := postMatrixRequest(t, gw5, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Yabanin-Workload": "team a"})
	require.Equal(t, http.StatusBadRequest, rec5.Code, rec5.Body.String())
	require.Equal(t, "invalid_workload_id", errorType(t, rec5))

	// Whitelist deny → 403; whitelist outage → 503.
	gw6, _, _ := newAdmissionMatrixGateway(t)
	gw6.wl = fakeAccess{allowed: false}
	rec6 := postMatrixRequest(t, gw6, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Org-Id": "o1"})
	require.Equal(t, http.StatusForbidden, rec6.Code, rec6.Body.String())
	require.Equal(t, "permission_denied_error", errorType(t, rec6))

	gw7, _, _ := newAdmissionMatrixGateway(t)
	gw7.wl = fakeAccess{err: errors.New("whitelist backend down")}
	rec7 := postMatrixRequest(t, gw7, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Org-Id": "o1"})
	require.Equal(t, http.StatusServiceUnavailable, rec7.Code, rec7.Body.String())
	require.Equal(t, "whitelist_check_unavailable", errorType(t, rec7))

	// Residency denial → 403 residency_policy_violation. Residency runs
	// in the admit() wrapper (admissionCore stops after the spend
	// checks), gated on out.OrgID != "" — a routed matrix request always
	// runs with the auth-stamped empty org, so the arm drives admit()
	// directly with a hand-stamped org.
	gw8, _, _ := newAdmissionMatrixGateway(t)
	gw8.residencyEnforcer = fakeResidency{dec: policy.Decision{Allowed: false, Region: "EU", Reason: "model not resident"}}
	req8 := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embeddings", strings.NewReader(embBody))
	req8.Header.Set("X-Org-Id", "o1")
	rec8 := httptest.NewRecorder()
	_, ok8 := gw8.admit(rec8, req8, admitInput{Endpoint: "embeddings", Model: "m", Body: []byte(embBody)})
	require.False(t, ok8)
	require.Equal(t, http.StatusForbidden, rec8.Code, rec8.Body.String())
	require.Equal(t, "residency_policy_violation", errorType(t, rec8))
}

// --- ADMIT-02: team budget gates --------------------------------------

func fam01Admit02(t *testing.T) {
	t.Helper()
	// X-Team-Id is an auth-stamped identity header (client copies are
	// stripped at ingress), so these arms drive admissionCore directly.
	hdr := map[string]string{"X-Team-Id": "t7"}

	// No budget configured → 403.
	gw, _, _ := newAdmissionMatrixGateway(t)
	gw.budgetEnforcer = fakeTeamBudget{err: budget.ErrNoBudget}
	rec, _, ok := fam01CoreCtx(t, gw, context.Background(), admissionCoreInput{Model: "m"}, hdr)
	require.False(t, ok)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Equal(t, "budget_not_configured", errorType(t, rec))

	// Budget exceeded → 429 + request.budget_exceeded carrying the
	// RESOLVED model name and the team scope.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	gw2.budgetEnforcer = fakeTeamBudget{err: budget.ErrBudgetExceeded}
	events, restore := fam01CaptureEvents(t)
	rec2, _, ok2 := fam01CoreCtx(t, gw2, context.Background(), admissionCoreInput{Model: "m"}, hdr)
	require.False(t, ok2)
	require.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	require.Equal(t, "budget_exceeded", errorType(t, rec2))
	ev := fam01FindEvent(events(), "request.budget_exceeded")
	require.NotNil(t, ev, "a team-budget refusal must publish request.budget_exceeded")
	require.Equal(t, "t7", ev.TeamID)
	require.Equal(t, "fim", ev.ModelRequested, "the budget event carries the RESOLVED model name")
	restore()

	// Backend failure → 503.
	gw3, _, _ := newAdmissionMatrixGateway(t)
	gw3.budgetEnforcer = fakeTeamBudget{err: errors.New("budget backend down")}
	rec3, _, ok3 := fam01CoreCtx(t, gw3, context.Background(), admissionCoreInput{Model: "m"}, hdr)
	require.False(t, ok3)
	require.Equal(t, http.StatusServiceUnavailable, rec3.Code, rec3.Body.String())
	require.Equal(t, "budget_check_unavailable", errorType(t, rec3))
}

// --- ADMIT-03: agent budget gates + dead-context silence ---------------

func fam01Admit03(t *testing.T) {
	t.Helper()
	agentReq := func(gw *gateway, err error) (*httptest.ResponseRecorder, bool) {
		gw.agentEnforcer = fakeAgentBudget{err: err}
		rec, _, ok := fam01CoreCtx(t, gw, context.Background(), admissionCoreInput{Model: "m"},
			map[string]string{"X-Agent-Id": "a1"})
		return rec, ok
	}

	// No agent budget configured → 403.
	gw, _, _ := newAdmissionMatrixGateway(t)
	rec, ok := agentReq(gw, budget.ErrNoAgentBudget)
	require.False(t, ok)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Equal(t, "agent_budget_not_configured", errorType(t, rec))

	// Agent budget exceeded → 429.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	rec2, ok2 := agentReq(gw2, budget.ErrAgentBudgetExceeded)
	require.False(t, ok2)
	require.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	require.Equal(t, "agent_budget_exceeded", errorType(t, rec2))

	// Backend failure → 503.
	gw3, _, _ := newAdmissionMatrixGateway(t)
	rec3, ok3 := agentReq(gw3, errors.New("agent budget backend down"))
	require.False(t, ok3)
	require.Equal(t, http.StatusServiceUnavailable, rec3.Code, rec3.Body.String())
	require.Equal(t, "agent_budget_check_unavailable", errorType(t, rec3))

	// Dead context: the fair admission returns ctx.Err() (not a shed) and
	// admissionCore writes NOTHING — recorder stays at its zero value.
	gw4, _, _ := newAdmissionMatrixGateway(t)
	gw4.fair = router.NewFairAdmission(router.FairAdmissionConfig{
		Capacity: 1, MaxPerTenant: 1, QueueLimit: 0,
		WaitTimeout: 50 * time.Millisecond, ShedRetryAfter: 90 * time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec4, _, ok4 := fam01CoreCtx(t, gw4, ctx, admissionCoreInput{Model: "m"}, nil)
	require.False(t, ok4)
	require.Equal(t, http.StatusOK, rec4.Code, "nothing was written")
	require.Empty(t, rec4.Body.String())
}

// --- ADMIT-04: workload cap, token budget, fair shed -------------------

func fam01Admit04(t *testing.T) {
	t.Helper()
	const embBody = `{"model":"m","input":"x"}`

	// Workload cap: preset a 100-µUSD window, saturate matrix-org's "w1"
	// window (the matrix fixture resolves the bearer to matrix-org and the
	// auth middleware strips client X-Org-Id copies, so a routed matrix
	// request admits under the resolved org), and the next request on
	// that workload is refused 429.
	gw, _, _ := newAdmissionMatrixGateway(t)
	presetWorkloadLedger(t, 100)
	l := workloadLedgerShared.Load()
	require.NotNil(t, l)
	l.Charge("matrix-org", "w1", money.MicroUSD(100))
	rec := postMatrixRequest(t, gw, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Yabanin-Workload": "w1"})
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	workloadDeniedEnvelope(t, rec.Body.Bytes())
	workloadLedgerShared.Store(nil)

	// Token budget: task scope at cap → 429 + Retry-After 60. The org
	// component is the auth-stamped resolved org (matrix-org).
	gw2, _, _ := newAdmissionMatrixGateway(t)
	gw2.tokenBudget = NewTokenBudget(1000, 0, time.Minute)
	gw2.tokenBudget.Record(TaskBudgetScope, "matrix-org", "tk9", 1000)
	rec2 := postMatrixRequest(t, gw2, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Yabanin-Task": "tk9"})
	require.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	require.Equal(t, "token_budget_exceeded", errorType(t, rec2))
	require.Equal(t, "60", rec2.Header().Get("Retry-After"))

	// Fair shed: capacity 1 held by an unreleased ticket, QueueLimit 0 →
	// immediate 429 with the capped Retry-After and the shed message.
	gw3, _, _ := newAdmissionMatrixGateway(t)
	gw3.fair = router.NewFairAdmission(router.FairAdmissionConfig{
		Capacity: 1, MaxPerTenant: 1, QueueLimit: 0,
		WaitTimeout: 50 * time.Millisecond, ShedRetryAfter: 90 * time.Second,
	})
	held, err := gw3.fair.Admit(context.Background(), "matrix-org", "w1")
	require.NoError(t, err)
	rec3 := postMatrixRequest(t, gw3, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Yabanin-Workload": "w1"})
	held.Release()
	require.Equal(t, http.StatusTooManyRequests, rec3.Code, rec3.Body.String())
	require.Equal(t, "rate_limit_exceeded", errorType(t, rec3))
	require.Equal(t, "60", rec3.Header().Get("Retry-After"), "Retry-After is capped at 60s")
	require.Contains(t, rec3.Body.String(), "gateway capacity reached")
}

// --- ADMIT-05: guard-hook deny + chat projection rebuild ----------------

// fam01Admit05 covers the shared guard sequence's refusal arms: the U1
// egress guard hooks in deny mode (a refusal before any resolution, with
// no upstream traffic) and the RT-04 typed-projection rebuild failing on a
// guarded body that is not a valid chat completion request.
func fam01Admit05(t *testing.T) {
	t.Helper()

	// Deny-mode hooks refuse the request at the shared core, before
	// resolution: 400 guard_denied, zero upstream hits.
	gw, _, hits := newAdmissionMatrixGateway(t)
	gw.guardHooks = guardhooks.New(guardhooks.ModeDeny)
	rec := postMatrixRequest(t, gw, "/v1/embeddings", "application/json",
		`{"model":"m","input":"card 4242 4242 4242 4242"}`, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "guard_denied", errorType(t, rec))
	require.Zero(t, hits.Load(), "a guard-denied request must not reach the wire")

	// The chat projection rebuild re-derives the typed request from the
	// GUARDED body (chat's Rebuild is a JSON decode). A body that fails
	// the rebuild is refused before resolution and publishes nothing.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	rec2, _, ok2 := fam01CoreCtx(t, gw2, context.Background(), admissionCoreInput{
		Model: "m",
		Body:  []byte(`{"broken":`),
		Rebuild: func(body []byte) error {
			var wire struct {
				Model string `json:"model"`
			}
			return json.Unmarshal(body, &wire)
		},
	}, nil)
	require.False(t, ok2)
	require.Equal(t, http.StatusBadRequest, rec2.Code, rec2.Body.String())
	require.Equal(t, "invalid_request_error", errorType(t, rec2))
	require.Contains(t, rec2.Body.String(), "malformed JSON")
}

// --- ADMIT-06: task default, spend skip, clean agent budget -------------

// fam01Admit06 covers the admitted-side arms of the tasking and spend
// stages: the deployment-level task default for untagged requests, the
// count_tokens spend opt-out bypassing a budget that would deny, and a
// funded agent budget.
func fam01Admit06(t *testing.T) {
	t.Helper()

	// No X-Yabanin-Task header → the deployment default tags the request.
	gw, _, _ := newAdmissionMatrixGateway(t)
	gw.taskTag = "dep-fam01"
	_, core, ok := fam01CoreCtx(t, gw, context.Background(), admissionCoreInput{Model: "m"}, nil)
	require.True(t, ok)
	require.Equal(t, "dep-fam01", core.TaskID,
		"an untagged request carries the deployment default task")

	// SkipSpendChecks (count_tokens is not spend): the team budget would
	// deny this identity, the opted-out request is admitted untouched.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	gw2.budgetEnforcer = fakeTeamBudget{err: budget.ErrBudgetExceeded}
	_, _, ok2 := fam01CoreCtx(t, gw2, context.Background(),
		admissionCoreInput{Model: "m", SkipSpendChecks: true},
		map[string]string{"X-Team-Id": "t7"})
	require.True(t, ok2, "the spend opt-out must bypass the team budget")

	// A funded agent budget admits the request.
	gw3, _, _ := newAdmissionMatrixGateway(t)
	gw3.agentEnforcer = fakeAgentBudget{}
	_, _, ok3 := fam01CoreCtx(t, gw3, context.Background(), admissionCoreInput{Model: "m"},
		map[string]string{"X-Agent-Id": "a1"})
	require.True(t, ok3, "an agent within its budget is admitted")
}

// --- ADMIT-07: fair success, no-hint shed, chat budget event ------------

// fam01Admit07 covers the fair-admission success path (the ticket rides
// the admitted core), the no-hint shed shape (a controller without a
// configured hint: no Retry-After header, no "retry in" suffix), and the
// chat-shaped team-budget event stamping the key owner.
func fam01Admit07(t *testing.T) {
	t.Helper()
	const embBody = `{"model":"m","input":"x"}`

	// Success: the admitted core holds its fair slot; released explicitly
	// so the shared fuzz t carries no held capacity into later cases.
	gw, _, _ := newAdmissionMatrixGateway(t)
	gw.fair = router.NewFairAdmission(router.FairAdmissionConfig{
		Capacity: 2, MaxPerTenant: 2, QueueLimit: 1,
		WaitTimeout: 50 * time.Millisecond, ShedRetryAfter: 90 * time.Second,
	})
	_, core, ok := fam01CoreCtx(t, gw, context.Background(), admissionCoreInput{Model: "m"}, nil)
	require.True(t, ok)
	require.NotNil(t, core.FairTicket, "an admitted request holds its fair slot")
	core.FairTicket.Release()

	// Shed without a configured hint: 429, NO Retry-After header, and the
	// message without the retry window.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	gw2.fair = router.NewFairAdmission(router.FairAdmissionConfig{
		Capacity: 1, MaxPerTenant: 1, QueueLimit: 0,
		WaitTimeout: 50 * time.Millisecond,
	})
	held, err := gw2.fair.Admit(context.Background(), "matrix-org", "w1")
	require.NoError(t, err)
	rec2 := postMatrixRequest(t, gw2, "/v1/embeddings", "application/json", embBody,
		map[string]string{"X-Yabanin-Workload": "w1"})
	held.Release()
	require.Equal(t, http.StatusTooManyRequests, rec2.Code, rec2.Body.String())
	require.Equal(t, "rate_limit_exceeded", errorType(t, rec2))
	require.Empty(t, rec2.Header().Get("Retry-After"),
		"a controller with no hint must omit Retry-After")
	require.Contains(t, rec2.Body.String(), "gateway capacity reached")
	require.NotContains(t, rec2.Body.String(), "retry in",
		"the no-hint shed message omits the retry window")

	// The chat-shaped budget refusal stamps the key owner on the event;
	// the non-chat shape omits it.
	hdr := map[string]string{"X-Team-Id": "t8", "X-User-Id": "u8"}
	gw3, _, _ := newAdmissionMatrixGateway(t)
	gw3.budgetEnforcer = fakeTeamBudget{err: budget.ErrBudgetExceeded}
	events, restore := fam01CaptureEvents(t)
	_, _, ok3 := fam01CoreCtx(t, gw3, context.Background(),
		admissionCoreInput{Model: "m", BudgetEventUser: true}, hdr)
	require.False(t, ok3)
	ev := fam01FindEvent(events(), "request.budget_exceeded")
	require.NotNil(t, ev, "a team-budget refusal must publish request.budget_exceeded")
	require.Equal(t, "u8", ev.UserID, "the chat-shaped event stamps the key owner")
	restore()

	gw4, _, _ := newAdmissionMatrixGateway(t)
	gw4.budgetEnforcer = fakeTeamBudget{err: budget.ErrBudgetExceeded}
	events4, restore4 := fam01CaptureEvents(t)
	_, _, ok4 := fam01CoreCtx(t, gw4, context.Background(),
		admissionCoreInput{Model: "m"}, hdr)
	require.False(t, ok4)
	ev4 := fam01FindEvent(events4(), "request.budget_exceeded")
	require.NotNil(t, ev4)
	require.Empty(t, ev4.UserID, "the non-chat budget event omits the user")
	restore4()
}

// --- ADMIT-08: workload cap environment contract ------------------------

// fam01Admit08 pins workloadCapFromEnv: unparsable, non-positive and
// out-of-range quotes select the disabled ledger, a valid quote converts
// exactly. The env variable is unset again before the arm returns so no
// later case inherits a configured cap.
func fam01Admit08(t *testing.T) {
	t.Helper()
	require.NoError(t, os.Unsetenv(WorkloadBudgetEnvUSD))
	defer func() { require.NoError(t, os.Unsetenv(WorkloadBudgetEnvUSD)) }()

	require.Zero(t, int64(workloadCapFromEnv()),
		"no configured cap keeps the ledger disabled")

	require.NoError(t, os.Setenv(WorkloadBudgetEnvUSD, "nope"))
	require.Zero(t, int64(workloadCapFromEnv()),
		"an unparsable cap keeps the ledger disabled")

	require.NoError(t, os.Setenv(WorkloadBudgetEnvUSD, "-5"))
	require.Zero(t, int64(workloadCapFromEnv()),
		"a non-positive cap keeps the ledger disabled")

	require.NoError(t, os.Setenv(WorkloadBudgetEnvUSD, "1e30"))
	require.Zero(t, int64(workloadCapFromEnv()),
		"an out-of-range quote keeps the ledger disabled")

	require.NoError(t, os.Setenv(WorkloadBudgetEnvUSD, "1.25"))
	want, err := money.FromUSD(1.25)
	require.NoError(t, err)
	require.Equal(t, int64(want), int64(workloadCapFromEnv()),
		"a valid quote converts exactly")
}

// --- ADMIT-09: residency remap shapes + the RT-02 final gate ------------

// fam01Admit09 drives admit() directly (residency and the final-candidate
// gate live in the admit wrapper, not the shared core): the NoRemap
// refusal for remap-incompatible endpoints, a remap followed through its
// re-resolution (candidate swap + region/pack headers), the remapped
// candidate's resolution outage, and the final gate denying a renamed
// candidate the admission whitelist never saw.
func fam01Admit09(t *testing.T) {
	t.Helper()
	const embBody = `{"model":"m","input":"x"}`
	admitReq := func() (*http.Request, *httptest.ResponseRecorder) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			"/v1/embeddings", strings.NewReader(embBody))
		req.Header.Set("X-Org-Id", "o1")
		return req, httptest.NewRecorder()
	}
	resolved := map[string]resolver.ModelInfo{
		"m":   {ModelName: "fim", Provider: "openai", Enabled: true},
		"rm1": {ModelName: "rm1-target", Provider: "openai", Enabled: true},
	}

	// A remap on a remap-incompatible endpoint is a refusal, not a swap.
	gw, _, _ := newAdmissionMatrixGateway(t)
	gw.residencyEnforcer = fakeResidency{dec: policy.Decision{
		Allowed: true, RemappedModel: "rm1", Region: "EU", Reason: "region pin"}}
	gw.res = fam01SelectiveResolver{known: resolved}
	req, rec := admitReq()
	_, ok := gw.admit(rec, req,
		admitInput{Endpoint: "embeddings", Model: "m", Body: []byte(embBody), NoRemap: true})
	require.False(t, ok)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Equal(t, "residency_policy_violation", errorType(t, rec))
	require.Contains(t, rec.Body.String(), "cannot be remapped")

	// A remap the endpoint accepts is followed through its re-resolution:
	// the candidate becomes the remapped target and the region + pack
	// headers ride the response.
	gw2, _, _ := newAdmissionMatrixGateway(t)
	gw2.residencyEnforcer = fakeResidency{dec: policy.Decision{
		Allowed: true, RemappedModel: "rm1", Region: "EU", PackID: "pack-eu", Reason: "region pin"}}
	gw2.res = fam01SelectiveResolver{known: resolved}
	req2, rec2 := admitReq()
	out2, ok2 := gw2.admit(rec2, req2,
		admitInput{Endpoint: "embeddings", Model: "m", Body: []byte(embBody)})
	require.True(t, ok2, rec2.Body.String())
	require.Equal(t, "rm1-target", out2.Info.ModelName, "the candidate is the remapped target")
	require.Equal(t, "EU", rec2.Header().Get("X-Residency-Region"))
	require.Equal(t, "pack-eu", rec2.Header().Get("X-Residency-Pack"))

	// The remapped candidate's resolution fails → 503; admit must deny
	// instead of swapping to an unresolved target.
	gw3, _, _ := newAdmissionMatrixGateway(t)
	gw3.residencyEnforcer = fakeResidency{dec: policy.Decision{
		Allowed: true, RemappedModel: "rm-bad", Region: "EU", Reason: "region pin"}}
	gw3.res = fam01OutageResolver{
		known: map[string]resolver.ModelInfo{
			"m": {ModelName: "fim", Provider: "openai", Enabled: true},
		},
		outage: map[string]bool{"rm-bad": true},
	}
	req3, rec3 := admitReq()
	_, ok3 := gw3.admit(rec3, req3,
		admitInput{Endpoint: "embeddings", Model: "m", Body: []byte(embBody)})
	require.False(t, ok3)
	require.Equal(t, http.StatusServiceUnavailable, rec3.Code, rec3.Body.String())
	require.Equal(t, "model_registry_unavailable", errorType(t, rec3))

	// RT-02: the admission whitelist checked the REQUESTED name while the
	// final gate re-checks the RESOLVED candidate — a key allowed for "m"
	// must not admit a renamed candidate it never saw.
	gw4, _, _ := newAdmissionMatrixGateway(t)
	gw4.wl = fam01SelectiveAccess{allowed: map[string]bool{"m": true}}
	gw4.res = fam01SelectiveResolver{known: map[string]resolver.ModelInfo{
		"m": {ModelName: "renamed", Provider: "openai", Enabled: true},
	}}
	req4, rec4 := admitReq()
	_, ok4 := gw4.admit(rec4, req4,
		admitInput{Endpoint: "embeddings", Model: "m", Body: []byte(embBody)})
	require.False(t, ok4)
	require.Equal(t, http.StatusForbidden, rec4.Code, rec4.Body.String())
	require.Equal(t, "permission_denied_error", errorType(t, rec4))
	require.Contains(t, rec4.Body.String(), "renamed")
}

// --- HOP-01: budgeted judge client guards ------------------------------

func fam01Hop01(t *testing.T) {
	t.Helper()
	// Unmarked meta: the recursion-exclusion contract refuses the call.
	up := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	client, req := newJudgeHopClient(t, up, nil)
	req.Meta = &pipeline.RequestMeta{Org: "org-judge"}
	_, err := client.JudgeChat(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "recursion-exclusion contract")
	require.Zero(t, up.hits.Load(), "an unmarked judge call must never reach the wire")

	// Pool not wired.
	wired := (&gateway{log: slog.New(slog.DiscardHandler)}).newBudgetedJudgeClient(
		llmjudge.ModelResolverFunc(func(context.Context, string) (llmjudge.Target, error) {
			return llmjudge.Target{}, nil
		}),
		llmjudge.KeyResolverFunc(func(context.Context, string, llmjudge.Target) (string, error) {
			return "", nil
		}),
	)
	_, isBudgeted := wired.(*budgetedJudgeClient)
	require.True(t, isBudgeted, "the drop-in wiring must return the budgeted judge client")

	client2, req2 := newJudgeHopClient(t, up, func(c *budgetedJudgeClient) { c.pool = nil })
	_, err = client2.JudgeChat(context.Background(), req2)
	require.Error(t, err)
	require.Contains(t, err.Error(), "pool is not wired")

	// Loop cap: the second hop on the same episode is refused fail-closed.
	loop := budget.NewLoopBudget(1, time.Minute)
	client3, req3 := newJudgeHopClient(t, up, func(c *budgetedJudgeClient) { c.loop = loop })
	ctx := requestid.NewContext(context.Background(), requestid.ID("fam01-hop1-loop"))
	_, err = client3.JudgeChat(ctx, req3)
	require.NoError(t, err, "the first hop is under the cap")
	_, err = client3.JudgeChat(ctx, req3)
	require.ErrorIs(t, err, budget.ErrLoopBudgetExceeded)
	require.Equal(t, int64(1), up.hits.Load(), "the refused hop must not reach the wire")
	loop.Release("fam01-hop1-loop")

	// Agent budget: the parent request's agent identity is checked G2.
	client4, req4 := newJudgeHopClient(t, up, func(c *budgetedJudgeClient) {
		c.agentEnforcer = fakeAgentBudget{err: budget.ErrAgentBudgetExceeded}
	})
	ctx4 := withPrincipal(requestid.NewContext(context.Background(), requestid.ID("fam01-hop1-agent")),
		principal{AgentID: "agent-1"})
	_, err = client4.JudgeChat(ctx4, req4)
	require.ErrorIs(t, err, budget.ErrAgentBudgetExceeded)
	require.Contains(t, err.Error(), "judge agent budget")
	require.Equal(t, int64(1), up.hits.Load(), "a budget-denied hop must not reach the wire")
}

// --- HOP-02: settle oracles -------------------------------------------

func fam01Hop02(t *testing.T) {
	t.Helper()
	// Success settles EXACT upstream usage and the priced cost.
	up := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	client, req := newJudgeHopClient(t, up, nil)
	events, restore := fam01CaptureEvents(t)
	ep := "fam01-hop2-settle"
	ctx := withPrincipal(requestid.NewContext(context.Background(), requestid.ID(ep)),
		principal{AgentID: "agent-1"})
	resp, err := client.JudgeChat(ctx, req)
	require.NoError(t, err)
	require.JSONEq(t, `{"verdict":"allow"}`, resp.Content)
	require.Equal(t, "gpt-4o-mini", resp.Model)
	require.Equal(t, int64(1), up.hits.Load())

	ev := fam01FindEvent(events(), "request.completed")
	require.NotNil(t, ev, "every judge hop must settle exactly one event")
	require.Equal(t, agentHopEndpoint, ev.Endpoint)
	require.Equal(t, ep, ev.RequestID)
	require.Equal(t, "org-judge", ev.OrgID)
	require.Equal(t, "agent-1", ev.AgentID)
	require.Equal(t, int64(11), ev.TokensIn, "EXACT upstream usage, never estimated")
	require.Equal(t, int64(7), ev.TokensOut)
	require.Equal(t, "provider", ev.UsageSource)
	require.Equal(t, "priced", ev.CostStatus)
	require.Empty(t, ev.Error)
	want := provider.ComputeCost(provider.Usage{
		PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18, Source: provider.UsageSourceProvider,
	}, "openai", "gpt-4o-mini").EstimatedCostUSD
	require.InDelta(t, want, ev.EstimatedCostUSD, 0)
	require.Empty(t, ev.Reservations, "off mode publishes no reserve tuples")
	sharedLoopBudget().Release(ep)
	restore()

	// Upstream failure settles the zero spend with the upstream_error
	// termination.
	up2 := &judgeHopUpstream{t: t, status: http.StatusInternalServerError, body: `{"error":"boom"}`}
	client2, req2 := newJudgeHopClient(t, up2, nil)
	events2, restore2 := fam01CaptureEvents(t)
	_, err = client2.JudgeChat(context.Background(), req2)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge upstream status 500")
	ev2 := fam01FindEvent(events2(), "request.completed")
	require.NotNil(t, ev2, "a failed hop still settles its (zero) spend")
	require.Equal(t, agentHopEndpoint, ev2.Endpoint)
	require.Equal(t, int64(500), ev2.StatusCode)
	require.NotEmpty(t, ev2.Error)
	require.Equal(t, int64(0), ev2.TokensIn)
	require.Equal(t, int64(0), ev2.TokensOut)
	require.Zero(t, ev2.EstimatedCostUSD)
	require.Equal(t, string(budget.TerminationUpstreamErr), ev2.Termination)
	restore2()

	// Workload charge: the first hop's settle charges the shared ledger,
	// so the second hop on the same workload identity is refused.
	up3 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	client3, req3 := newJudgeHopClient(t, up3, nil)
	presetWorkloadLedger(t, 1)
	defer workloadLedgerShared.Store(nil)
	wctx := withLabels(requestid.NewContext(context.Background(), requestid.ID("fam01-hop2-wl")),
		labels.Result{Labels: labels.Set{metaLabelWorkload: "wJ2"}})
	_, err = client3.JudgeChat(wctx, req3)
	require.NoError(t, err, "the first hop on an unspent window is admitted")
	_, err = client3.JudgeChat(wctx, req3)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge workload budget")
	require.Equal(t, int64(1), up3.hits.Load(), "the refused hop must not reach the wire again")
	sharedLoopBudget().Release("fam01-hop2-wl")
}

// --- HOP-03: §5 admission matrix over live Postgres (Docker) ----------

func fam01Hop03(t *testing.T) {
	t.Helper()
	fam01RequireDocker(t)
	pool := testdb.Postgres(t)
	up := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	priced := fam01AdmissionFor(pool, true)
	empty := fam01AdmissionFor(pool, false)

	hop := func(adm *budget.Admission, org, ep string) error {
		client, req := newJudgeHopClient(t, up, func(c *budgetedJudgeClient) { c.admission = adm })
		if org != "" {
			req.Meta = judgeHopMeta(org)
		}
		err := func() error {
			ctx := requestid.NewContext(context.Background(), requestid.ID(ep))
			_, err := client.JudgeChat(ctx, req)
			return err
		}()
		sharedLoopBudget().Release(ep)
		return err
	}

	// (a) reservations off for the deploy: the hop succeeds unreserved.
	require.NoError(t, hop(nil, "", "fam01-hop3-a"), "a nil admission controller is the legacy behavior")

	// (b) org off under a global-enforce ceiling: EffectiveMode keeps the
	// org at off — success without reserve tuples.
	orgB := fam01SeedOrg(t, pool, "off", true, 0)
	eventsB, restoreB := fam01CaptureEvents(t)
	require.NoError(t, hop(priced, orgB, "fam01-hop3-b"))
	evB := fam01FindEvent(eventsB(), "request.completed")
	require.NotNil(t, evB)
	require.Empty(t, evB.Reservations, "an off org settles no reserve tuples")
	restoreB()

	// (c) shadow + unpriced: the would-deny is recorded, the hop proceeds.
	orgC := fam01SeedOrg(t, pool, "shadow", true, 0)
	require.NoError(t, hop(empty, orgC, "fam01-hop3-c"), "shadow never denies")

	// (d) shadow + priced + zero balance: grant refusal recorded, proceeds.
	orgD := fam01SeedOrg(t, pool, "shadow", true, 0)
	require.NoError(t, hop(priced, orgD, "fam01-hop3-d"))

	// (e) enforce + unpriced: the estimator fails closed (I3) before any
	// upstream traffic.
	hitsBefore := up.hits.Load()
	orgE := fam01SeedOrg(t, pool, "enforce", true, 0)
	err := hop(empty, orgE, "fam01-hop3-e")
	require.Error(t, err)
	require.ErrorIs(t, err, budget.ErrUnpricedModel)
	require.Contains(t, err.Error(), "judge hop budget admission")
	require.Equal(t, hitsBefore, up.hits.Load(), "an unpriced enforce hop must not reach the wire")

	// (f) enforce + priced + no capacity source (no org_credits row).
	orgF := fam01SeedOrg(t, pool, "enforce", false, 0)
	err = hop(priced, orgF, "fam01-hop3-f")
	require.Error(t, err)
	require.ErrorIs(t, err, budget.ErrNoCapacitySource)
	require.Equal(t, hitsBefore, up.hits.Load(), "a hop without a capacity source must not reach the wire")

	// (g) enforce + priced + funded wallet: reserved, settled, completed.
	orgG := fam01SeedOrg(t, pool, "enforce", true, 5000)
	eventsG, restoreG := fam01CaptureEvents(t)
	require.NoError(t, hop(priced, orgG, "fam01-hop3-g"))
	evG := fam01FindEvent(eventsG(), "request.completed")
	require.NotNil(t, evG)
	require.NotEmpty(t, evG.Reservations, "an enforce-mode hop must carry its reserve tuples")
	require.Equal(t, string(budget.TerminationCompleted), evG.Termination, "the settled hop terminates completed")
	require.Equal(t, int64(1), up.hits.Load()-hitsBefore, "exactly the funded hop reached the wire")
	restoreG()

	// (h) enforce + funded + key-resolve failure: the §5 reservation exists,
	// the confirmed start never commits — Finalize returns the reserved
	// bound at zero spend and nothing settles. The escrow proof snapshots
	// LocalEscrow inside the failing key resolver (after the reservation):
	// Reserve granted the bound AND held it inflight, so idle escrow is
	// flat at the resolver; the release drops the inflight hold at zero
	// spend, so idle rises by exactly the reserved bound — the expected
	// bound is derived independently of the delta by re-planning the
	// hop's own budget request (the same estimate Reserve copied into
	// the reservation), and zero spend is pinned independently by the
	// wallet balance and the empty wire.
	// The wallet and no-dispatch checks stay independent facts.
	orgH := fam01SeedOrg(t, pool, "enforce", true, 5000)
	eventsH, restoreH := fam01CaptureEvents(t)
	hitsH := up.hits.Load()
	escrowAtKey := money.MicroUSD(-1)
	hclient, hreq := newJudgeHopClient(t, up, func(c *budgetedJudgeClient) {
		c.admission = priced
		c.keys = llmjudge.KeyResolverFunc(func(context.Context, string, llmjudge.Target) (string, error) {
			escrowAtKey = priced.LocalEscrow() // post-reserve: bound held in inflight
			return "", errors.New("fam01-hop3-h: no judge key")
		})
	})
	if orgH != "" {
		hreq.Meta = judgeHopMeta(orgH)
	}
	// The expected release is derived independently of the measured
	// delta: re-planning the hop's own budget request against the same
	// admission yields the exact scope bounds Reserve copied into the
	// reservation.
	targetH, terr := hclient.resolveTarget(context.Background(), hreq.ModelRef)
	require.NoError(t, terr)
	planH, perr := priced.Plan(context.Background(), hclient.hopBudgetRequest(context.Background(), hreq, targetH))
	require.NoError(t, perr)
	var heldBound money.MicroUSD
	for _, sb := range planH.Scopes {
		heldBound += sb.Bound
	}
	require.Greater(t, int64(heldBound), int64(0), "the fixture must reserve a positive bound")
	escrowBefore := priced.LocalEscrow()
	_, err = hclient.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop3-h")), hreq)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge key resolve")
	require.GreaterOrEqual(t, int64(escrowAtKey), int64(0), "the key resolver must have observed the reserved escrow")
	require.Equal(t, escrowBefore, escrowAtKey, "the live reservation granted and held its bound in inflight: idle escrow flat")
	require.Equal(t, heldBound, priced.LocalEscrow()-escrowAtKey, "Finalize returned exactly the plan-derived reserved bound at zero spend")
	require.Equal(t, hitsH, up.hits.Load(), "the never-dispatched hop must not reach the wire")
	require.Nil(t, fam01FindEvent(eventsH(), "request.completed"), "an undispatched hop settles nothing")
	restoreH()
	sharedLoopBudget().Release("fam01-hop3-h")
	var balance int64
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT balance_cents FROM org_credits WHERE org_id = $1`, orgH).Scan(&balance))
	require.Equal(t, int64(5000), balance, "the released reservation must not spend the wallet")
}

// --- HOP-04: dispatch-local failures, wire read/translate arms, terminal
// commit ladder, zero-cost charge (hermetic) ---------------------------

// fam01Hop04 drives the seams between admission and settlement that the
// seed corpus could not reach before: never-dispatched releases (key
// resolve failure, model-resolve failure with the §5 stage never
// consulted, unwired upstream URL, failed durable start on a nil
// invocation store), the wire connect failure against a test-owned
// bound-but-not-listening socket (kernel ECONNREFUSED), a NaN
// temperature the wire encoder refuses (the judge request encode arm),
// a 200 body truncated under its declared Content-Length
// (the judge upstream read arm), 200 bodies the provider adapter cannot
// translate or parse into a verdict (the judge upstream translate
// response arm over the anthropic decoder, plus the openai identity
// shapes), the anthropic response_format rejection (the judge request
// translate arm), the terminal-facts commit ladder (a deterministic
// failure withholds the event after exactly one commit attempt; a
// transient 40001 recommits after the backoff and settles exactly one
// matching completion), the unwired-admission legacy proceed, the
// nil-models literal target resolution, the zero-cost workload charge
// that consumes no window, and the nil-meta team scope. Every wire case
// is one JudgeChat round trip with literal expected effects — the caller
// error, exactly one RequestID-matched request.completed event with its
// termination, wire status and zero spend — and each episode releases
// its shared-loop hop inline per the shared-fuzz-t contract. The settle
// provider fallback (a target with no provider name priced as literal
// "openai") and the nil-store terminal commit on an admitted identity
// are exercised directly on the helper contracts JudgeChat structurally
// shadows.
//
// Structural caps reported to the record: the nil-store arm of
// commitHopTerminal is exercised directly on an admitted identity —
// through JudgeChat the store is always wired before dispatch, so the
// arm stays unreachable there — and the releaseUndispatched structural
// sentinel is exercised directly on a zero client; JudgeChat's
// never-dispatched path still always carries its callErr, so the
// fallback stays unreachable through the transport, and the enforce-mode
// never-dispatched release with a live reservation lives in fam01Hop03
// (h) behind Docker.
func fam01Hop04(t *testing.T) {
	t.Helper()

	// 1. Key resolve failure: the hop never dispatches, nothing settles.
	up := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events, restore := fam01CaptureEvents(t)
	client, req := newJudgeHopClient(t, up, func(c *budgetedJudgeClient) {
		c.keys = llmjudge.KeyResolverFunc(func(context.Context, string, llmjudge.Target) (string, error) {
			return "", errors.New("fam01-hop4: no judge key")
		})
	})
	_, err := client.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-key")), req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge key resolve")
	require.Zero(t, up.hits.Load(), "a key-less hop must not reach the wire")
	require.Nil(t, fam01FindEvent(events(), "request.completed"), "an undispatched hop settles nothing")
	restore()
	sharedLoopBudget().Release("fam01-hop4-key")

	// 1b. Model-resolve failure: a resolver error fails the hop before
	// the §5 stage — no plan, no reserve, no wire, no settlement.
	up1b := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events1b, restore1b := fam01CaptureEvents(t)
	loaderCalls := 0
	admission1b := budget.NewAdmission(nil,
		budget.ScopedRateSource{Base: budget.BaseRateSource{Pricer: fam01Pricer{}}},
		nil, "fam01-hop4-model", budget.ModeEnforce,
		func(context.Context, string) (budget.OrgSettings, error) {
			loaderCalls++
			return budget.OrgSettings{Mode: budget.ModeEnforce}, nil
		}, budget.DefaultAdmissionConfig())
	var sawRef string
	modelErr := errors.New("fam01-hop4: model ref refused")
	client1b, req1b := newJudgeHopClient(t, up1b, func(c *budgetedJudgeClient) {
		c.admission = admission1b
		c.models = llmjudge.ModelResolverFunc(func(_ context.Context, ref string) (llmjudge.Target, error) {
			sawRef = ref
			return llmjudge.Target{}, modelErr
		})
	})
	_, err = client1b.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-model")), req1b)
	require.Error(t, err)
	require.ErrorIs(t, err, modelErr, "the resolver sentinel must propagate through the wrap chain")
	require.Contains(t, err.Error(), "judge model resolve")
	require.NotContains(t, err.Error(), "judge hop budget admission", "the failure predates the §5 stage")
	require.Equal(t, "gpt-4o-mini", sawRef, "the resolver observed the hop's requested ModelRef")
	require.Zero(t, loaderCalls, "the §5 stage never ran: no plan estimated, nothing reserved")
	require.Zero(t, up1b.hits.Load(), "a model-less hop must not reach the wire")
	require.Nil(t, fam01FindEvent(events1b(), "request.completed"), "an undispatched hop settles nothing")
	restore1b()
	sharedLoopBudget().Release("fam01-hop4-model")

	// 2. Unwired upstream URL: the pool refuses it before any client.
	up2 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events2, restore2 := fam01CaptureEvents(t)
	client2, req2 := newJudgeHopClient(t, up2, func(c *budgetedJudgeClient) {
		c.models = llmjudge.ModelResolverFunc(func(_ context.Context, m string) (llmjudge.Target, error) {
			return llmjudge.Target{Model: m, Provider: "openai", UpstreamURL: "not-a-url"}, nil
		})
	})
	_, err = client2.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-url")), req2)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge upstream client")
	require.Zero(t, up2.hits.Load(), "an unroutable hop must not reach the wire")
	require.Nil(t, fam01FindEvent(events2(), "request.completed"), "an undispatched hop settles nothing")
	restore2()
	sharedLoopBudget().Release("fam01-hop4-url")

	// 3. Nil invocation store: the durable start fails closed BEFORE the
	// wire — zero provider arrivals on an unaccounted hop.
	up3 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events3, restore3 := fam01CaptureEvents(t)
	client3, req3 := newJudgeHopClient(t, up3, func(c *budgetedJudgeClient) { c.invocations = nil })
	_, err = client3.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-store")), req3)
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.Contains(t, err.Error(), "judge hop durable start")
	require.Zero(t, up3.hits.Load(), "a hop without a durable start must not reach the wire")
	require.Nil(t, fam01FindEvent(events3(), "request.completed"), "an undispatched hop settles nothing")
	restore3()
	sharedLoopBudget().Release("fam01-hop4-store")

	// 4. Unwired admission: the legacy proceed — the hop succeeds
	// unreserved and settles without reserve tuples.
	up4 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events4, restore4 := fam01CaptureEvents(t)
	client4, req4 := newJudgeHopClient(t, up4, func(c *budgetedJudgeClient) { c.admission = nil })
	resp, err := client4.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-noadm")), req4)
	require.NoError(t, err)
	require.JSONEq(t, `{"verdict":"allow"}`, resp.Content)
	require.Equal(t, 1, fam01CountEvents(events4(), "request.completed", "fam01-hop4-noadm"))
	ev4 := fam01FindEventFor(events4(), "request.completed", "fam01-hop4-noadm")
	require.NotNil(t, ev4)
	require.Empty(t, ev4.Reservations, "an unwired admission publishes no reserve tuples")
	restore4()
	sharedLoopBudget().Release("fam01-hop4-noadm")

	// 5. Wire connect failure against a test-owned bound-but-not-listening
	// socket: the fd is bound to an ephemeral loopback port and held open
	// for the whole call, so nothing can listen there and the kernel
	// answers ECONNREFUSED deterministically — the oracle never depends
	// on a released port staying free. The durable start is already
	// committed, so the hop settles its zero spend with the
	// upstream_error termination.
	guardFd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	require.NoError(t, syscall.Bind(guardFd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	guardAddr, err := syscall.Getsockname(guardFd)
	require.NoError(t, err)
	refuseURL := fmt.Sprintf("http://127.0.0.1:%d", guardAddr.(*syscall.SockaddrInet4).Port)
	t.Cleanup(func() { _ = syscall.Close(guardFd) })
	up5 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events5, restore5 := fam01CaptureEvents(t)
	client5, req5 := newJudgeHopClient(t, up5, func(c *budgetedJudgeClient) {
		c.models = llmjudge.ModelResolverFunc(func(_ context.Context, m string) (llmjudge.Target, error) {
			return llmjudge.Target{Model: m, Provider: "openai", UpstreamURL: refuseURL}, nil
		})
	})
	_, err = client5.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-conn")), req5)
	require.Error(t, err)
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
	require.Contains(t, err.Error(), "judge upstream call")
	ev5 := fam01FindEventFor(events5(), "request.completed", "fam01-hop4-conn")
	require.NotNil(t, ev5, "a wire-failed hop still settles its zero spend")
	require.Equal(t, 1, fam01CountEvents(events5(), "request.completed", "fam01-hop4-conn"))
	require.Contains(t, ev5.Error, "judge upstream call")
	require.Equal(t, string(budget.TerminationUpstreamErr), ev5.Termination)
	require.Zero(t, ev5.EstimatedCostUSD)
	restore5()
	sharedLoopBudget().Release("fam01-hop4-conn")

	// 6. A 200 body the adapter translates (identity) but that does not
	// parse as a completion: the hop billed a zero-usage completion, the
	// event settled completed, and the caller gets the parse error.
	up6 := &judgeHopUpstream{t: t, status: http.StatusOK, body: "not json at all"}
	events6, restore6 := fam01CaptureEvents(t)
	client6, req6 := newJudgeHopClient(t, up6, nil)
	_, err = client6.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-parse")), req6)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge upstream response parse")
	ev6 := fam01FindEventFor(events6(), "request.completed", "fam01-hop4-parse")
	require.NotNil(t, ev6)
	require.Equal(t, 1, fam01CountEvents(events6(), "request.completed", "fam01-hop4-parse"))
	require.Empty(t, ev6.Error, "the wire answered 200: the settle error stays empty")
	require.Equal(t, string(budget.TerminationCompleted), ev6.Termination)
	restore6()
	sharedLoopBudget().Release("fam01-hop4-parse")

	// 7. A 200 completion with no choices: same settled-zero shape, the
	// caller gets the choices error.
	up7 := &judgeHopUpstream{t: t, status: http.StatusOK, body: `{"choices":[]}`}
	events7, restore7 := fam01CaptureEvents(t)
	client7, req7 := newJudgeHopClient(t, up7, nil)
	_, err = client7.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-choices")), req7)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge upstream response has no choices")
	ev7 := fam01FindEventFor(events7(), "request.completed", "fam01-hop4-choices")
	require.NotNil(t, ev7)
	require.Equal(t, 1, fam01CountEvents(events7(), "request.completed", "fam01-hop4-choices"))
	require.Equal(t, string(budget.TerminationCompleted), ev7.Termination)
	restore7()
	sharedLoopBudget().Release("fam01-hop4-choices")

	// 8. Terminal facts deterministic failure: the ladder breaks after one
	// attempt, logs, withholds the event, and surfaces the commit error.
	up8 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events8, restore8 := fam01CaptureEvents(t)
	detStore := &fakeInvocationStore{factsErr: errors.New("fam01-terminal-facts-deterministic-failure")}
	client8, req8 := newJudgeHopClient(t, up8, func(c *budgetedJudgeClient) { c.invocations = detStore })
	_, err = client8.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-det")), req8)
	require.Error(t, err)
	require.Contains(t, err.Error(), "fam01-terminal-facts-deterministic-failure")
	require.Equal(t, 1, detStore.factsCalls, "a deterministic commit failure must not retry")
	require.Nil(t, fam01FindEvent(events8(), "request.completed"), "a failed terminal commit withholds the event")
	restore8()
	sharedLoopBudget().Release("fam01-hop4-det")

	// 9. Terminal facts transient 40001: the ladder recommits after the
	// backoff and settles exactly one event.
	up9 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events9, restore9 := fam01CaptureEvents(t)
	trStore := &fakeInvocationStore{factsErrs: []error{&pgconn.PgError{Code: "40001"}, nil}}
	client9, req9 := newJudgeHopClient(t, up9, func(c *budgetedJudgeClient) { c.invocations = trStore })
	resp9, err := client9.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-retry")), req9)
	require.NoError(t, err)
	require.JSONEq(t, `{"verdict":"allow"}`, resp9.Content)
	require.Equal(t, 2, trStore.factsCalls, "the transient collision recommits exactly once")
	ev9 := fam01FindEventFor(events9(), "request.completed", "fam01-hop4-retry")
	require.NotNil(t, ev9, "the recommitted hop publishes its event")
	require.Equal(t, 1, fam01CountEvents(events9(), "request.completed", "fam01-hop4-retry"), "exactly one matching completion despite the transient collision")
	require.Equal(t, string(budget.TerminationCompleted), ev9.Termination)
	restore9()
	sharedLoopBudget().Release("fam01-hop4-retry")

	// 10. Zero-usage priced completion: the workload charge is exactly zero
	// and consumes no window — a second hop on the identity is admitted.
	up10 := &judgeHopUpstream{t: t, status: http.StatusOK,
		body: `{"choices":[{"message":{"content":"{\"verdict\":\"allow\"}"}}],` +
			`"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`}
	events10, restore10 := fam01CaptureEvents(t)
	presetWorkloadLedger(t, 1)
	defer workloadLedgerShared.Store(nil)
	client10, req10 := newJudgeHopClient(t, up10, nil)
	wctx := withLabels(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-zero")),
		labels.Result{Labels: labels.Set{metaLabelWorkload: "wHop04"}})
	_, err = client10.JudgeChat(wctx, req10)
	require.NoError(t, err)
	_, err = client10.JudgeChat(wctx, req10)
	require.NoError(t, err, "a zero-charge hop consumes no workload window")
	require.Equal(t, 2, fam01CountEvents(events10(), "request.completed", "fam01-hop4-zero"), "both zero-charge hops settle")
	ev10 := fam01FindEventFor(events10(), "request.completed", "fam01-hop4-zero")
	require.NotNil(t, ev10)
	require.Zero(t, ev10.EstimatedCostUSD, "zero upstream usage prices to exactly zero")
	require.Equal(t, int64(2), up10.hits.Load())
	restore10()
	sharedLoopBudget().Release("fam01-hop4-zero")

	// 11. A 200 body shorter than its declared Content-Length: the client
	// read fails with an unexpected EOF — the judge upstream read arm,
	// staged deterministically with no port or timing dependence. The hop
	// settles its zero spend with the upstream_error termination and the
	// event carries the 200 wire status.
	up11 := &judgeHopUpstream{t: t, status: http.StatusOK, raw: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("x"))
	}}
	events11, restore11 := fam01CaptureEvents(t)
	client11, req11 := newJudgeHopClient(t, up11, nil)
	_, err = client11.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-read")), req11)
	require.Error(t, err)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Contains(t, err.Error(), "judge upstream read")
	require.Equal(t, int64(1), up11.hits.Load())
	ev11 := fam01FindEventFor(events11(), "request.completed", "fam01-hop4-read")
	require.NotNil(t, ev11, "a truncated-body hop still settles its zero spend")
	require.Equal(t, 1, fam01CountEvents(events11(), "request.completed", "fam01-hop4-read"))
	require.Contains(t, ev11.Error, "judge upstream read")
	require.Equal(t, string(budget.TerminationUpstreamErr), ev11.Termination)
	require.Equal(t, int64(http.StatusOK), ev11.StatusCode, "the wire answered 200 before the body truncated")
	require.Zero(t, ev11.EstimatedCostUSD)
	restore11()
	sharedLoopBudget().Release("fam01-hop4-read")

	// 12. Provider anthropic, a 200 body that is no Anthropic Messages
	// object: the adapter's real decoder fails inside the judge upstream
	// translate response arm — reached through TranslateResponse, not the
	// openai identity translation. The json_object guarantee is dropped
	// for this hop so the request translation maps cleanly.
	up12 := &judgeHopUpstream{t: t, status: http.StatusOK, body: "not json at all", provider: "anthropic"}
	events12, restore12 := fam01CaptureEvents(t)
	client12, req12 := newJudgeHopClient(t, up12, nil)
	reqNoFormat := req12
	reqNoFormat.ResponseJSON = false
	_, err = client12.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-anth")), reqNoFormat)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge upstream translate response")
	require.Contains(t, err.Error(), "decode anthropic response")
	require.Equal(t, int64(1), up12.hits.Load())
	ev12 := fam01FindEventFor(events12(), "request.completed", "fam01-hop4-anth")
	require.NotNil(t, ev12, "an untranslatable 200 hop still settles its zero spend")
	require.Equal(t, 1, fam01CountEvents(events12(), "request.completed", "fam01-hop4-anth"))
	require.Contains(t, ev12.Error, "judge upstream translate response")
	require.Equal(t, string(budget.TerminationUpstreamErr), ev12.Termination)
	require.Equal(t, int64(http.StatusOK), ev12.StatusCode)
	require.Zero(t, ev12.EstimatedCostUSD)
	restore12()
	sharedLoopBudget().Release("fam01-hop4-anth")

	// 13. Provider anthropic with the JSON response guarantee: the adapter
	// rejects response_format json_object at request translation — the
	// judge request translate arm, a prepare-stage failure with zero
	// provider arrivals and no settlement.
	up13 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody, provider: "anthropic"}
	events13, restore13 := fam01CaptureEvents(t)
	client13, req13 := newJudgeHopClient(t, up13, nil)
	_, err = client13.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-reqfmt")), req13)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge request translate")
	// The wrapper alone would accept any translation failure: pin the
	// adapter's own rejection of the unmapped JSON guarantee.
	require.Contains(t, err.Error(), `response_format "json_object" has no equivalent`)
	require.Equal(t, int64(0), up13.hits.Load(), "a request-translation failure never reaches the wire")
	require.Equal(t, 0, fam01CountEvents(events13(), "request.completed", "fam01-hop4-reqfmt"))
	restore13()
	sharedLoopBudget().Release("fam01-hop4-reqfmt")

	// 14. A NaN temperature: a fully marked, otherwise valid request the
	// wire encoder refuses — json.Marshal rejects the float, so the
	// marshal arm of prepareJudgeHop fails with the judge request encode
	// wrap: a prepare-stage failure with zero provider arrivals, no
	// settlement and no completions.
	up14 := &judgeHopUpstream{t: t, status: http.StatusOK, body: judgeHopOKBody}
	events14, restore14 := fam01CaptureEvents(t)
	client14, req14 := newJudgeHopClient(t, up14, nil)
	reqNaN := req14
	reqNaN.Temperature = math.NaN()
	_, err = client14.JudgeChat(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-nan")), reqNaN)
	require.Error(t, err)
	require.Contains(t, err.Error(), "judge request encode")
	var unsupported *json.UnsupportedValueError
	require.ErrorAs(t, err, &unsupported)
	require.Equal(t, int64(0), up14.hits.Load(), "an unencodable hop never reaches the wire")
	require.Equal(t, 0, fam01CountEvents(events14(), "request.completed", "fam01-hop4-nan"))
	restore14()
	sharedLoopBudget().Release("fam01-hop4-nan")

	// 15. Nil model resolver: the bare ref is the literal target.
	lit, rerr := (&budgetedJudgeClient{}).resolveTarget(context.Background(), "fam01-ref")
	require.NoError(t, rerr)
	require.Equal(t, llmjudge.Target{Model: "fam01-ref"}, lit)

	// 16. Nil meta carries no team scope.
	require.Equal(t, "", hopTeamScope(nil))

	// 17. The releaseUndispatched defensive sentinel, exercised directly
	// on a zero client: JudgeChat's never-dispatched path always carries
	// its callErr, so this validates the helper's separately documented
	// fallback (a transport reporting success without dispatching), not a
	// wire path.
	sentinel := (&budgetedJudgeClient{}).releaseUndispatched(nil, nil)
	require.EqualError(t, sentinel, "judge hop never dispatched")

	// 18. The settle provider fallback: a target with no provider name is
	// priced as literal "openai" before ComputeCost. The event fact is
	// pinned against an independently computed openai quote — positive,
	// while the same usage under an unnamed provider prices exactly zero,
	// so the equality proves the fallback fired. Nil reservation and a
	// request context without a workload label keep the call free of
	// Finalize and workload charges; the hop settles completed with
	// exactly one event and no error.
	events18, restore18 := fam01CaptureEvents(t)
	usage18 := provider.Usage{PromptTokens: 111, CompletionTokens: 37}
	target18 := llmjudge.Target{Model: "gpt-4o-mini"}
	expected18 := provider.ComputeCost(usage18, "openai", "gpt-4o-mini")
	require.Positive(t, expected18.EstimatedCostUSD, "the fixture must price positive under the openai name")
	require.Zero(t, provider.ComputeCost(usage18, "", "gpt-4o-mini").EstimatedCostUSD,
		"an unnamed provider would price exactly zero: the equality below proves the fallback")
	client18 := &budgetedJudgeClient{log: judgeHopLogger(t), now: time.Now}
	err = client18.settle(requestid.NewContext(context.Background(), requestid.ID("fam01-hop4-prov")),
		judgeHopRequest("gpt-4o-mini"), target18, time.Now(), usage18, http.StatusOK, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, fam01CountEvents(events18(), "request.completed", "fam01-hop4-prov"))
	ev18 := fam01FindEventFor(events18(), "request.completed", "fam01-hop4-prov")
	require.NotNil(t, ev18)
	require.Equal(t, expected18.EstimatedCostUSD, ev18.EstimatedCostUSD,
		"the settled cost must be the openai-quoted value, not the unnamed zero")
	require.Equal(t, string(budget.TerminationCompleted), ev18.Termination, "a settled success completes")
	require.Empty(t, ev18.Error)
	require.Empty(t, ev18.Reservations, "a nil reservation publishes no reserve tuples")
	restore18()

	// 19. The nil-store terminal commit on an ADMITTED identity fails
	// closed: the wrapped ErrInvocationStoreUnavailable names the exact
	// invocation, the event stays unstamped and nothing publishes.
	events19, restore19 := fam01CaptureEvents(t)
	h19 := newInvocationIdentity("org-judge", "fam01-hop4-nostore", "sess", "key", "skey", "gpt-4o-mini")
	require.NoError(t, h19.beginPaidDispatch(context.Background(), &fakeInvocationStore{}, invocationKindJudge))
	require.True(t, h19.Admitted(), "the fixture must start from an admitted identity")
	client19 := &budgetedJudgeClient{log: judgeHopLogger(t), now: time.Now}
	ev19 := &eventpub.Event{}
	err = client19.commitHopTerminal(context.Background(), h19, ev19)
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.Contains(t, err.Error(), "admitted invocation")
	require.Contains(t, err.Error(), h19.ID(), "the wrap must name the exact invocation")
	require.Contains(t, err.Error(), "nil store")
	require.Zero(t, ev19.TS, "the nil store returns before the terminal stamp")
	require.Nil(t, fam01FindEvent(events19(), "request.completed"), "a failed commit publishes nothing")
	restore19()
}

// --- NATIVE-01: native Messages JSON tool gate (hermetic) -------------

// fam01Native01 drives the TOOL-02 native JSON gate directly with
// literal bodies (no HTTP stand — the SSE surface is a separate record):
// gateNativeToolUseJSON for byte identity, envelope tolerance and the
// exact re-marshaled strip results, nativeBlockAllowed for the per-block
// drop/name/isTool decisions, nativeStopReason for the finish reader.
// Every rewritten case pins the expected bytes independently as a
// literal: the gate re-marshals the envelope map, so members come out
// sorted and every surviving member and block is the raw byte-verbatim
// JSON the input carried.
//
// Marshal-fallback caps reported to the record: the json.Marshal error
// arms of gateNativeToolUseJSON (kept-list and envelope) are not
// constructible — every kept block and every envelope member originates
// from a successful json.Unmarshal of the same input bytes, so both
// marshals always succeed; the arms are defense-in-depth only.
func fam01Native01(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	// 1. No policy engine wired: the gate is a byte-identity no-op.
	reply := `{"id":"n1","type":"message","content":[{"type":"tool_use","id":"t1","name":"bash","input":{}}],"stop_reason":"tool_use"}`
	got, denied := (&gateway{}).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Nil(t, denied)
	require.Equal(t, reply, string(got), "no policy engine: byte identity")

	// 2. Gates live, the body is not a shaped message envelope: not JSON
	//    at all, a bare array, a missing content member, a non-array
	//    content member, an empty content array — every one passes
	//    through byte-identical with no denial.
	policies := []toolpolicy.Policy{denyTool("bash")}
	for _, broken := range []string{
		`totally not json`,
		`[]`,
		`{"id":"n2c"}`,
		`{"content":"just text"}`,
		`{"content":[]}`,
	} {
		got, denied = gateWith(policies...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(broken))
		require.Empty(t, denied, "an unshaped envelope denies nothing")
		require.Equal(t, broken, string(got), "an unshaped envelope passes untouched")
	}

	// 3. A content block that is not a JSON object: nativeBlockAllowed
	//    cannot parse it into a block head, so it passes (no drop, no
	//    name, not a tool) and the reply keeps byte identity.
	drop, name, isTool := gateWith(policies...).nativeBlockAllowed(ctx, "org-1", "*", json.RawMessage(`42`))
	require.False(t, drop)
	require.Empty(t, name)
	require.False(t, isTool)
	reply = `{"id":"n3","type":"message","content":[42],"stop_reason":"end_turn"}`
	got, denied = gateWith(policies...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Empty(t, denied)
	require.Equal(t, reply, string(got), "a non-object content block passes untouched")

	// 4. A nameless tool_use declaration fails closed: dropped without a
	//    metric name (the gate-level denial list stays empty), and with
	//    every call removed a stranded tool_use finish rewrites.
	drop, name, isTool = gateWith(policies...).nativeBlockAllowed(ctx, "org-1", "*",
		json.RawMessage(`{"type":"tool_use","id":"t4","name":"","input":{}}`))
	require.True(t, drop, "a nameless tool_use is an ambiguous declaration")
	require.Empty(t, name, "a nameless denial carries no metric name")
	require.True(t, isTool)
	reply = `{"id":"n4","type":"message","content":[{"type":"tool_use","id":"t4","name":"","input":{}}],"stop_reason":"tool_use"}`
	got, denied = gateWith(policies...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Empty(t, denied)
	require.Equal(t, `{"content":[],"id":"n4","stop_reason":"end_turn","type":"message"}`,
		string(got), "the nameless declaration is stripped and the finish rewrites")

	// 5. An allowed named tool_use with NO input member: the guard sees
	//    the canonical empty document; nothing is dropped.
	drop, name, isTool = gateWith(denyTool("shell")).nativeBlockAllowed(ctx, "org-1", "*",
		json.RawMessage(`{"type":"tool_use","id":"t5","name":"bash"}`))
	require.False(t, drop)
	require.Equal(t, "bash", name)
	require.True(t, isTool)
	reply = `{"id":"n5","type":"message","content":[{"type":"tool_use","id":"t5","name":"bash"}],"stop_reason":"tool_use"}`
	got, denied = gateWith(denyTool("shell")).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Empty(t, denied)
	require.Equal(t, reply, string(got), "an allowed absent-input tool_use passes untouched")

	// 5b. A valid args rule anchored to exactly `{}` denies the
	//     absent-input call under its name, the gate removes it, and the
	//     stranded tool_use finish rewrites to end_turn — a skipped
	//     guard would leave the allow winner unopposed and pass. The
	//     rule does NOT tell which layer evaluated the empty document:
	//     the gate's emptyNativeInput canonicalization and GuardArgs'
	//     own len==0 normalization both converge on "{}", so a nil
	//     argument supplied by the caller is indistinguishable here.
	//     Pattern note: the rule text must survive two parsers — it is
	//     embedded raw into the rules JSON, where an escaped brace is an
	//     invalid escape sequence and the row would fail closed as a
	//     malformed rule, and it must match the two-byte document in
	//     RE2, where a bare `^[{}]$` is a single-character class. Two
	//     consecutive character classes, `^[{][}]$`, satisfy both.
	emptyRules := []toolpolicy.Policy{sseArgsDenyRow("bash", `^[{][}]$`)}
	drop, name, isTool = gateWith(emptyRules...).nativeBlockAllowed(ctx, "org-1", "*",
		json.RawMessage(`{"type":"tool_use","id":"t5b","name":"bash"}`))
	require.True(t, drop, "the empty-document rule denies the absent-input call")
	require.Equal(t, "bash", name)
	require.True(t, isTool)
	reply = `{"id":"n5b","type":"message","content":[{"type":"tool_use","id":"t5b","name":"bash"}],"stop_reason":"tool_use"}`
	got, denied = gateWith(emptyRules...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Equal(t, []string{"bash"}, denied)
	require.Equal(t, `{"content":[],"id":"n5b","stop_reason":"end_turn","type":"message"}`,
		string(got), "the absent-input call is stripped and the finish rewrites")

	// 5c. The same rule must leave a NONEMPTY argument untouched: a
	//     malformed or over-broad rule would deny everything
	//     (fail-closed), so this pass proves the denial above comes
	//     from the anchored empty-document match, not from rule
	//     compilation failing.
	drop, name, isTool = gateWith(emptyRules...).nativeBlockAllowed(ctx, "org-1", "*",
		json.RawMessage(`{"type":"tool_use","id":"t5c","name":"bash","input":{"x":1}}`))
	require.False(t, drop, "a nonempty document does not match the empty anchor")
	require.Equal(t, "bash", name)
	require.True(t, isTool)
	reply = `{"id":"n5c","type":"message","content":[{"type":"tool_use","id":"t5c","name":"bash","input":{"x":1}}],"stop_reason":"tool_use"}`
	got, denied = gateWith(emptyRules...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Empty(t, denied)
	require.Equal(t, reply, string(got), "a nonempty argument passes untouched under the same rule")

	// 6. A denied named tool_use: dropped under its name, counted once
	//    per tool, and the all-denied tool_use finish rewrites to
	//    end_turn. Expected bytes: surviving members verbatim, members
	//    sorted by the envelope re-marshal.
	reply = `{"id":"n6","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"text","text":"working"},{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`
	deniedBefore := testutil.ToFloat64(metrics.ToolPolicyDeniedTotal.WithLabelValues("org-1", "bash"))
	got, denied = gateWith(denyTool("bash")).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ToolPolicyDeniedTotal.WithLabelValues("org-1", "bash"))-deniedBefore,
		"the denied tool name counts exactly once")
	require.Equal(t, []string{"bash"}, denied)
	require.Equal(t,
		`{"content":[{"type":"text","text":"working"}],"id":"n6","model":"claude-upstream","role":"assistant","stop_reason":"end_turn","type":"message","usage":{"input_tokens":3,"output_tokens":4}}`,
		string(got), "the denied block is stripped and the stranded finish rewrites")

	// 7. A declared-args guard denial (allow row with deny_regex): the
	//    matched call is dropped exactly like a deny row, under its name.
	argsPolicies := []toolpolicy.Policy{sseArgsDenyRow("calculator", "SECRET-TOKEN")}
	drop, name, isTool = gateWith(argsPolicies...).nativeBlockAllowed(ctx, "org-1", "*",
		json.RawMessage(`{"type":"tool_use","id":"t7","name":"calculator","input":{"expr":"SECRET-TOKEN-123 + 1"}}`))
	require.True(t, drop)
	require.Equal(t, "calculator", name)
	require.True(t, isTool)
	reply = `{"id":"n7","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_9","name":"calculator","input":{"expr":"SECRET-TOKEN-123 + 1"}}],"stop_reason":"tool_use"}`
	got, denied = gateWith(argsPolicies...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Equal(t, []string{"calculator"}, denied)
	require.Equal(t,
		`{"content":[],"id":"n7","model":"claude-upstream","role":"assistant","stop_reason":"end_turn","type":"message"}`,
		string(got), "an args-guard denial strips the call and rewrites the finish")

	// 8. A NON-STRING stop_reason: nativeStopReason refuses it, so the
	//    all-denied repair leaves the raw member untouched.
	reason, ok := nativeStopReason(json.RawMessage(`42`))
	require.False(t, ok, "a non-string stop_reason is not readable")
	require.Empty(t, reason)
	reason, ok = nativeStopReason(json.RawMessage(`"tool_use"`))
	require.True(t, ok)
	require.Equal(t, "tool_use", reason)
	reply = `{"id":"n8","type":"message","content":[{"type":"tool_use","name":"bash","input":{}}],"stop_reason":42}`
	got, denied = gateWith(policies...).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Equal(t, []string{"bash"}, denied)
	require.Equal(t, `{"content":[],"id":"n8","stop_reason":42,"type":"message"}`,
		string(got), "a non-string stop_reason is not rewritten")

	// 9. Mixed allowed + denied: the allowed call survives verbatim and
	//    a survivor keeps the loop alive — the finish stays tool_use.
	reply = `{"id":"n9","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"t1","name":"bash","input":{}},{"type":"tool_use","id":"t2","name":"calculator","input":{"expr":"2+2"}}],"stop_reason":"tool_use"}`
	got, denied = gateWith(denyTool("bash")).gateNativeToolUseJSON(ctx, "org-1", "*", []byte(reply))
	require.Equal(t, []string{"bash"}, denied)
	require.Equal(t,
		`{"content":[{"type":"tool_use","id":"t2","name":"calculator","input":{"expr":"2+2"}}],"id":"n9","model":"claude-upstream","role":"assistant","stop_reason":"tool_use","type":"message"}`,
		string(got), "a survivor keeps its call and the original tool_use finish")
}

// --- generated contract: varying-input oracles (hermetic, no Docker) ---

// fam01SafeName folds arbitrary seed bytes into a bounded identifier that is
// safe to interpolate into JSON wire bodies and registry lookups. Bytes
// outside [A-Za-z0-9._-] are dropped; the name caps at 64 runes; an empty
// fold falls back to a constant so every payload yields a usable input.
func fam01SafeName(seed []byte) string {
	var b strings.Builder
	for _, c := range seed {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-':
			b.WriteByte(c)
		}
		if b.Len() == 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "fam01-gen"
	}
	return b.String()
}

// fam01Generated is the ACTIVE half of the fuzz contract: any non-seed
// payload (the empty input included — len != 1 or first byte outside
// 0x01..0x10) drives three varying-input oracles, one per family. The
// empty payload is a deliberate boundary: the ADMIN arm must see the
// empty bootstrap password refused, while ADMIT/HOP fold it to the
// constant fallback name. Each arm derives its input purely
// from the payload, computes the expected behavior independently of the
// implementation under test, and asserts literal expectations. Everything
// here is hermetic — no Docker, no database, one throwaway httptest server
// per hop arm, a local loop budget, and a local event observer — so the
// arms can run unboundedly under -fuzz without leaking state.
func fam01Generated(t *testing.T, seed []byte) {
	t.Helper()
	// ADMIN: boundary parsing of the bootstrap password from the raw bytes.
	pw := seed
	if len(pw) > 128 {
		pw = pw[:128]
	}
	got, err := readAdminPassword(true, bytes.NewReader(pw))
	trimmed := strings.TrimRight(string(pw), "\r\n")
	if trimmed == "" {
		require.Error(t, err, "an all-blank stdin password must be refused")
		require.Contains(t, err.Error(), "password from --password-stdin is empty")
		require.Empty(t, got)
	} else {
		require.NoError(t, err)
		require.Equal(t, trimmed, got, "the stdin password is trimmed of its line ending only")
	}

	// ADMIT: resolution of the payload-derived model name.
	fam01GeneratedAdmit(t, fam01SafeName(seed))

	// HOP: the payload-derived judge target riding the wire.
	fam01GeneratedHop(t, fam01SafeName(seed))
}

// fam01GeneratedAdmit resolves the derived name against a fixed one-entry
// registry. Known "m" → admitted with the resolved info and no envelope;
// anything else → 404 not_found_error + request.invalid carrying the EXACT
// requested name. The gateway is a minimal literal (no server, no cleanup
// registration) so a campaign cannot accumulate leaked resources.
func fam01GeneratedAdmit(t *testing.T, name string) {
	t.Helper()
	gw := &gateway{
		cfg: config.Gateway{},
		log: slog.New(slog.DiscardHandler),
		res: fam01SelectiveResolver{
			known: map[string]resolver.ModelInfo{
				"m": {ModelName: "fim", Provider: "openai", Enabled: true},
			},
			miss: resolver.ModelInfo{ModelName: "fam01-fb", Fallback: true},
		},
		pool:      upstream.NewPool(upstream.Options{}),
		eventNote: func(*eventpub.Event) {},
	}
	gw.unknownModelPolicy = "reject"

	events, restore := fam01CaptureEvents(t)
	defer restore()
	rec, core, ok := fam01CoreCtx(t, gw, context.Background(), admissionCoreInput{Model: name}, nil)
	if name == "m" {
		require.True(t, ok, "the known model resolves and is admitted")
		require.Equal(t, "fim", core.Info.ModelName)
		require.Empty(t, rec.Body.String(), "admissionCore itself writes nothing on success")
		require.Nil(t, fam01FindEvent(events(), "request.invalid"), "a known model publishes no invalid event")
		return
	}
	require.False(t, ok, "an unknown model is rejected under the reject policy")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Equal(t, "not_found_error", errorType(t, rec))
	require.Contains(t, rec.Body.String(), "model_not_found")
	ev := fam01FindEvent(events(), "request.invalid")
	require.NotNil(t, ev, "the unknown-model rejection must publish request.invalid")
	require.Equal(t, name, ev.ModelRequested, "the event carries the exact requested name")
	require.Equal(t, int64(http.StatusNotFound), ev.StatusCode,
		"the refusal event carries the exact wire status for the typed refusal history")
}

// fam01GeneratedHop sends one judge hop whose TARGET is the derived name and
// proves the resolution rode the wire: the captured request body carries it
// as the JSON "model", the recursion-exclusion marker header is present, and
// the parsed verdict comes back. The loop budget and upstream server are
// local to the call, so repeated campaign iterations stay independent.
func fam01GeneratedHop(t *testing.T, ref string) {
	t.Helper()
	var gotBody, gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read judge wire body: %v", err)
		}
		gotBody, gotHeader = string(b), r.Header.Get(llmjudge.JudgeHeader)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(judgeHopOKBody))
	}))
	defer srv.Close()

	client := NewBudgetedJudgeClient(
		upstream.NewPool(upstream.Options{}),
		llmjudge.ModelResolverFunc(func(_ context.Context, m string) (llmjudge.Target, error) {
			return llmjudge.Target{Model: m, Provider: "openai", UpstreamURL: srv.URL}, nil
		}),
		llmjudge.KeyResolverFunc(func(context.Context, string, llmjudge.Target) (string, error) {
			return "upstream-key", nil
		}),
		budget.NewAdmission(nil, budget.ScopedRateSource{}, nil, "fam01-gen", budget.ModeOff, nil, budget.AdmissionConfig{}),
		budget.NewLoopBudget(2, time.Minute),
		nil, nil, judgeHopLogger(t),
		// Preview2 durable accounting (additive option — the positional
		// signature stays source-compatible).
		WithJudgeInvocationStore(&fakeInvocationStore{}),
	)
	req := judgeHopRequest(ref)

	ctx := requestid.NewContext(context.Background(), requestid.ID("fam01-gen-hop"))
	resp, err := client.JudgeChat(ctx, req)
	require.NoError(t, err)
	require.JSONEq(t, `{"verdict":"allow"}`, resp.Content)
	require.Equal(t, llmjudge.JudgeLabelValue, gotHeader, "the judge marker must ride the wire")
	var wire struct {
		Model string `json:"model"`
	}
	require.NoError(t, json.Unmarshal([]byte(gotBody), &wire))
	require.Equal(t, ref, wire.Model, "the resolved target model must be the wire model")

	// Preview3 seed-gate block demand: the conservative selector widens this
	// package (the PR adds package-level state), so the constructor's
	// nil-logger default — the "Span 131" branch — must be reachable from the
	// SEED corpus itself. The gwcov unit test covers the branch, but the fuzz
	// gate replays only this corpus, whose retained text seeds drive this arm
	// deterministically. Build the client through the exported constructor
	// with a NIL logger, pin the slog.Default() fallback, then settle one
	// full hop on a fresh episode so the settle-path Debug runs under the
	// process default logger without a nil-pointer panic. The option keeps
	// this call site's opts-loop coverage; the first client above keeps its
	// own non-nil logger and wire-shape oracles.
	dlClient := NewBudgetedJudgeClient(
		upstream.NewPool(upstream.Options{}),
		llmjudge.ModelResolverFunc(func(_ context.Context, m string) (llmjudge.Target, error) {
			return llmjudge.Target{Model: m, Provider: "openai", UpstreamURL: srv.URL}, nil
		}),
		llmjudge.KeyResolverFunc(func(context.Context, string, llmjudge.Target) (string, error) {
			return "upstream-key", nil
		}),
		budget.NewAdmission(nil, budget.ScopedRateSource{}, nil, "fam01-gen-dl", budget.ModeOff, nil, budget.AdmissionConfig{}),
		budget.NewLoopBudget(2, time.Minute),
		nil, nil, nil, // NIL logger: the constructor must default to slog.Default()
		WithJudgeInvocationStore(&fakeInvocationStore{}),
	)
	dlc, ok := dlClient.(*budgetedJudgeClient)
	require.True(t, ok, "the constructor must return the package-local client")
	require.Equal(t, slog.Default(), dlc.log, "a nil log argument must default to slog.Default()")

	events, restore := fam01CaptureEvents(t)
	dlResp, dlErr := dlClient.JudgeChat(
		requestid.NewContext(context.Background(), requestid.ID("fam01-gen-hop-dl")),
		judgeHopRequest(ref),
	)
	require.NoError(t, dlErr)
	require.JSONEq(t, `{"verdict":"allow"}`, dlResp.Content)
	restore()
	require.NotNil(t, fam01FindEvent(events(), "request.completed"),
		"the nil-logger hop must settle exactly one completion event")
}
