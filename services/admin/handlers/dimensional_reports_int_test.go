//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

type reportSessionBarrierStore struct {
	*adminstore.Store
	afterValidation func(context.Context) error
	once            sync.Once
}

func (s *reportSessionBarrierStore) GetAdminUserByID(ctx context.Context, id string) (*adminstore.AdminUser, error) {
	user, err := s.Store.GetAdminUserByID(ctx, id)
	if err == nil {
		s.once.Do(func() { err = s.afterValidation(ctx) })
	}
	return user, err
}

func TestMountedSavedDimensionalReportRootDemotedBeforeSnapshot(t *testing.T) {
	app := testdb.PostgresApp(t, "sg")
	h, store := dbRBACRouter(t, app)
	org, owner := savedReportOrg(t, store, "demoted")
	require.NoError(t, store.DeleteOrgMembership(t.Context(), owner, org))
	root := true
	require.NoError(t, store.UpdateAdminUser(t.Context(), owner, nil, &root))
	read := reportHTTPClient(t.Context(), h.SetupRouter(), sweepSessionCookie(t, "test-session-key", owner))
	require.Equal(t, http.StatusNoContent, read(http.MethodPut, org, "", reportHTTPFixture).Code)

	for _, tc := range []struct {
		name, method string
		change       func(context.Context) error
	}{
		{"GET demoted", http.MethodGet, func(ctx context.Context) error {
			demoted := false
			return store.UpdateAdminUser(ctx, owner, nil, &demoted)
		}},
		{"PUT deactivated", http.MethodPut, func(ctx context.Context) error {
			return store.UpdateAdminUserActive(ctx, owner, false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, store.UpdateAdminUser(t.Context(), owner, nil, &root))
			fresh, _ := dbRBACRouter(t, app)
			fresh.store = &reportSessionBarrierStore{Store: store, afterValidation: tc.change}
			call := reportHTTPClient(t.Context(), fresh.SetupRouter(), sweepSessionCookie(t, "test-session-key", owner))
			assertSavedReportNotFound(t, call(tc.method, org, "", reportHTTPFixture))
		})
	}
}

func TestMountedSavedDimensionalReport(t *testing.T) {
	pool := testdb.Postgres(t)
	app := testdb.PostgresApp(t, "sg")
	h, store := dbRBACRouter(t, app)
	first, owner := savedReportOrg(t, store, "a")
	second, peer := savedReportOrg(t, store, "b")
	_, err := store.SetOrgMembership(t.Context(), owner, second, adminstore.RoleReader)
	require.NoError(t, err)
	_, err = store.SetOrgMembership(t.Context(), peer, first, adminstore.RoleReader)
	require.NoError(t, err)
	seedSavedReportObservations(t, store, first, second)
	read := reportHTTPClient(t.Context(), h.SetupRouter(), sweepSessionCookie(t, "test-session-key", owner))
	write := read(http.MethodPut, first, "", reportHTTPFixture)
	require.Equal(t, http.StatusNoContent, write.Code, write.Body.String())
	require.Equal(t, http.StatusNoContent, read(http.MethodPut, first, "", reportHTTPFixture).Code)
	assertSavedReportSQL(t, pool, first, owner)

	fresh, _ := dbRBACRouter(t, app)
	read = reportHTTPClient(t.Context(), fresh.SetupRouter(), sweepSessionCookie(t, "test-session-key", owner))
	assertSavedReportResult(t, read(http.MethodGet, first, "", ""), first)
	require.Equal(t, http.StatusBadRequest, read(http.MethodGet, first, "&request_id=other", "").Code)
	assertSavedReportNotFound(t, read(http.MethodGet, second, "", ""))
	other := reportHTTPClient(t.Context(), fresh.SetupRouter(), sweepSessionCookie(t, "test-session-key", peer))
	assertSavedReportNotFound(t, other(http.MethodGet, first, "", ""))
	assertSavedReportRevocationSnapshot(t, pool, app, first, owner)
	_, err = store.SetOrgMembership(t.Context(), owner, first, adminstore.RolePartner)
	require.NoError(t, err)
	assertSavedReportNotFound(t, read(http.MethodGet, first, "", ""))
	require.NoError(t, store.DeleteOrgMembership(t.Context(), owner, first))
	assertSavedReportNotFound(t, read(http.MethodGet, first, "", ""))
	assertSavedReportNotFound(t, read(http.MethodPut, first, "", strings.Replace(reportHTTPFixture, "same-request", "other", 1)))
	assertSavedReportSQL(t, pool, first, owner)
}

type reportDefinitionBarrier struct {
	afterAuthorization func(context.Context)
}

type reportAuthorizationTraceKey struct{}

func (b reportDefinitionBarrier) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if strings.Contains(query.SQL, "JOIN admin_org_memberships") {
		return context.WithValue(ctx, reportAuthorizationTraceKey{}, true)
	}
	return ctx
}

func (b reportDefinitionBarrier) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryEndData) {
	if query.Err == nil && ctx.Value(reportAuthorizationTraceKey{}) == true {
		b.afterAuthorization(ctx)
	}
}

func assertSavedReportRevocationSnapshot(t *testing.T, ownerPool, app *pgxpool.Pool, org, owner string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var barrierCalls int
	cfg := app.Config()
	cfg.ConnConfig.Tracer = reportDefinitionBarrier{afterAuthorization: func(ctx context.Context) {
		barrierCalls++
		if barrierCalls == 1 {
			revokeAndReplaceSavedReport(t, ctx, ownerPool, org, owner)
		}
	}}
	traced, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer traced.Close()
	h, store := dbRBACRouter(t, traced)
	read := reportHTTPClient(ctx, h.SetupRouter(), sweepSessionCookie(t, "test-session-key", owner))
	assertSavedReportResult(t, read(http.MethodGet, org, "", ""), org)
	assertSavedReportNotFound(t, read(http.MethodGet, org, "", ""))
	require.Equal(t, 2, barrierCalls, "both requests must check authorization")

	_, err = store.SetOrgMembership(ctx, owner, org, adminstore.RoleReader)
	require.NoError(t, err)
	_, err = ownerPool.Exec(ctx, `UPDATE dimensional_reports SET request_id = 'same-request' WHERE org_id = $1 AND owner_id = $2`, org, owner)
	require.NoError(t, err)
}

func revokeAndReplaceSavedReport(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, owner string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `DELETE FROM admin_org_memberships WHERE org_id = $1 AND user_id = $2`, org, owner)
	require.NoError(t, err)
	// A split transaction would read this canary instead of the original definition.
	_, err = tx.Exec(ctx, `UPDATE dimensional_reports SET request_id = 'after-revocation' WHERE org_id = $1 AND owner_id = $2`, org, owner)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	var request string
	require.NoError(t, pool.QueryRow(ctx, `SELECT request_id FROM dimensional_reports WHERE org_id = $1 AND owner_id = $2`, org, owner).Scan(&request))
	require.Equal(t, "after-revocation", request)
}

func savedReportOrg(t *testing.T, store *adminstore.Store, suffix string) (string, string) {
	t.Helper()
	key := fmt.Sprintf("saved-report-%s-%d", suffix, time.Now().UnixNano())
	org, err := store.CreateOrganization(t.Context(), "Saved report fixture", key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(context.Background(), org.ID) })
	user, err := store.CreateAdminUser(t.Context(), key+"@example.test", "Report reader", "unused-test-hash", false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteAdminUser(context.Background(), user.ID) })
	_, err = store.SetOrgMembership(t.Context(), user.ID, org.ID, adminstore.RoleReader)
	require.NoError(t, err)
	return org.ID, user.ID
}

func reportHTTPClient(ctx context.Context, router http.Handler, cookie *http.Cookie) func(string, string, string, string) *httptest.ResponseRecorder {
	return func(method, org, extra, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, "/api/admin/dimensions/report-presets?org_id="+org+extra, strings.NewReader(body))
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		if method == http.MethodPut {
			const csrf = "saved-report-test-csrf"
			req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
}

func seedSavedReportObservations(t *testing.T, store *adminstore.Store, first, second string) {
	t.Helper()
	for _, fixture := range []struct{ org, tenant, event, request, instant, value, precision string }{
		{first, first, "inside", "same-request", "2026-12-01T00:00:00.000000001Z", `"12.340001"`, "estimated"},
		{first, first, "unknown", "same-request", "2026-12-01T00:00:00.000000002Z", `null`, "unknown"},
		{first, first, "upper", "same-request", "2026-12-02T00:00:00Z", `"99"`, "exact"},
		{first, first, "other-request", "different-request", "2026-12-01T00:00:00.000000001Z", `"98"`, "exact"},
		{first, "other-tenant", "other-tenant", "same-request", "2026-12-01T00:00:00.000000001Z", `"97"`, "exact"},
		{second, first, "foreign", "same-request", "2026-12-01T00:00:00.000000001Z", `"96"`, "exact"},
	} {
		var component dimensions.Component
		require.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"event_id":%q,"component_id":"energy","request_id":%q,"tenant_id":%q,"meter":"energy.grid","unit":"Wh","quantity":%s,"precision":%q,"source_kind":"telemetry","source_ref":"fixture-meter","method":"meter-reading","factor_version":"factor-1","event_time":%q,"effective_time":%q,"boundary":"measurement","lifecycle":"provisional"}`,
			fixture.event, fixture.request, fixture.tenant, fixture.value, fixture.precision, fixture.instant, fixture.instant), &component))
		require.NoError(t, store.StoreDimensionalComponents(t.Context(), fixture.org, []dimensions.Component{component}))
	}
}

func assertSavedReportResult(t *testing.T, w *httptest.ResponseRecorder, org string) {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var doc struct {
		Org     string           `json:"org_id"`
		Tenant  string           `json:"tenant_id"`
		Request string           `json:"request_id"`
		Version int              `json:"definition_version"`
		From    string           `json:"from"`
		To      string           `json:"to"`
		Total   int              `json:"total"`
		Rows    []map[string]any `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
	require.Equal(t, []any{org, org, "same-request", 1, "2026-12-01T00:00:00.000000001Z", "2026-12-02T00:00:00Z", 2},
		[]any{doc.Org, doc.Tenant, doc.Request, doc.Version, doc.From, doc.To, doc.Total})
	require.Len(t, doc.Rows, 2)
	require.Equal(t, "unknown", doc.Rows[0]["event_id"])
	require.NotContains(t, doc.Rows[0], "quantity")
	require.Equal(t, []any{"inside", "12.340001", "Wh", "estimated", "meter-reading", "factor-1"},
		[]any{doc.Rows[1]["event_id"], doc.Rows[1]["quantity"], doc.Rows[1]["unit"], doc.Rows[1]["precision"], doc.Rows[1]["method"], doc.Rows[1]["factor_version"]})
}

func assertSavedReportNotFound(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"not found"}`, w.Body.String())
}

func assertSavedReportSQL(t *testing.T, pool *pgxpool.Pool, org, owner string) {
	t.Helper()
	var request, from, to string
	var version, audited int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT request_id, window_from, window_to, definition_version
		FROM dimensional_reports WHERE org_id=$1::uuid AND owner_id=$2::uuid`, org, owner).Scan(&request, &from, &to, &version))
	require.Equal(t, []any{"same-request", "2026-12-01T00:00:00.000000001Z", "2026-12-02T00:00:00Z", 1}, []any{request, from, to, version})
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM admin_audit_logs
		WHERE action='dimensional_report.save' AND resource=$1`, "organization:"+org).Scan(&audited))
	require.Equal(t, 2, audited)
}
