//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

type registryMountedRow struct {
	OrgID, Meter, Unit, Description, SourceKind, SourceRef, Boundary string
	Version                                                          int
	CreatedAt                                                        time.Time
}

func registryMountedRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org string) []registryMountedRow {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT org_id::text, meter, unit, description, source_kind, source_ref, boundary, version, created_at
		FROM dimensional_meters WHERE org_id=$1::uuid ORDER BY meter, version`, org)
	require.NoError(t, err)
	defer rows.Close()
	var result []registryMountedRow
	for rows.Next() {
		var row registryMountedRow
		require.NoError(t, rows.Scan(&row.OrgID, &row.Meter, &row.Unit, &row.Description, &row.SourceKind,
			&row.SourceRef, &row.Boundary, &row.Version, &row.CreatedAt))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func TestMountedDimensionalRegistryScopes_RealStore(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	a, err := store.CreateOrganization(ctx, "Registry A "+run, "registry-a-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, a.ID) })
	b, err := store.CreateOrganization(ctx, "Registry B "+run, "registry-b-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, b.ID) })
	operatorA := dbSweepIdentity(t, pool, store, run, a.ID, string(adminstore.RoleOperator))
	readerA := dbSweepIdentity(t, pool, store, run, a.ID, string(adminstore.RoleReader))
	operatorB := dbSweepIdentity(t, pool, store, run, b.ID, string(adminstore.RoleOperator))

	do := func(cookie *http.Cookie, method, org, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, "/api/admin/meters?org_id="+org, strings.NewReader(body))
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		if method == http.MethodPost {
			const csrf = "cm-registry-test-csrf"
			req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	const meterA = `{"meter":"usage.cost","unit":"USD","description":"registry A","source_kind":"gateway","source_ref":"registry-a","boundary":"measurement"}`
	const meterB = `{"meter":"usage.cost","unit":"USD","description":"registry B","source_kind":"gateway","source_ref":"registry-b","boundary":"measurement"}`
	const meterAAppend = `{"meter":"usage.cost","unit":"USD","description":"registry A revised","source_kind":"gateway","source_ref":"registry-a","boundary":"measurement"}`
	const denied = `{"meter":"usage.denied","unit":"USD","description":"denied","source_kind":"gateway","source_ref":"denied","boundary":"measurement"}`
	require.Empty(t, registryMountedRows(t, ctx, pool, a.ID))
	require.Empty(t, registryMountedRows(t, ctx, pool, b.ID))
	w := do(operatorA, http.MethodPost, a.ID, meterA)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.JSONEq(t, `{"meter":"usage.cost","unit":"USD","version":1,"description":"registry A","source_kind":"gateway","source_ref":"registry-a","boundary":"measurement"}`, w.Body.String())
	firstBody := w.Body.String()
	w = do(operatorB, http.MethodPost, b.ID, meterB)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.JSONEq(t, `{"meter":"usage.cost","unit":"USD","version":1,"description":"registry B","source_kind":"gateway","source_ref":"registry-b","boundary":"measurement"}`, w.Body.String())

	firstRowsA := registryMountedRows(t, ctx, pool, a.ID)
	firstRowsB := registryMountedRows(t, ctx, pool, b.ID)
	require.Len(t, firstRowsA, 1)
	require.Len(t, firstRowsB, 1)
	require.Equal(t, []registryMountedRow{{a.ID, "usage.cost", "USD", "registry A", "gateway", "registry-a", "measurement", 1, firstRowsA[0].CreatedAt}}, firstRowsA)
	require.Equal(t, []registryMountedRow{{b.ID, "usage.cost", "USD", "registry B", "gateway", "registry-b", "measurement", 1, firstRowsB[0].CreatedAt}}, firstRowsB)
	require.NotZero(t, firstRowsA[0].CreatedAt)
	require.NotZero(t, firstRowsB[0].CreatedAt)

	w = do(operatorA, http.MethodPost, a.ID, meterA)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, firstBody, w.Body.String(), "identical replay returns the complete original definition")
	replayRowsA := registryMountedRows(t, ctx, pool, a.ID)
	require.Equal(t, firstRowsA, replayRowsA, "identical replay leaves the exact SQL row and timestamp unchanged")

	w = do(operatorA, http.MethodPost, a.ID, meterAAppend)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.JSONEq(t, `{"meter":"usage.cost","unit":"USD","version":2,"description":"registry A revised","source_kind":"gateway","source_ref":"registry-a","boundary":"measurement"}`, w.Body.String())
	rowsA := registryMountedRows(t, ctx, pool, a.ID)
	rowsB := registryMountedRows(t, ctx, pool, b.ID)
	require.Len(t, rowsA, 2)
	require.Len(t, rowsB, 1)
	require.Equal(t, []registryMountedRow{
		{a.ID, "usage.cost", "USD", "registry A", "gateway", "registry-a", "measurement", 1, firstRowsA[0].CreatedAt},
		{a.ID, "usage.cost", "USD", "registry A revised", "gateway", "registry-a", "measurement", 2, rowsA[1].CreatedAt},
	}, rowsA, "append preserves every field and timestamp of version one")
	require.NotZero(t, rowsA[1].CreatedAt)
	require.NotEqual(t, rowsA[0].CreatedAt, rowsA[1].CreatedAt, "each appended version has its own creation timestamp")
	require.Equal(t, firstRowsB, rowsB, "appending in organization A does not change organization B")

	for _, tc := range []struct {
		cookie                      *http.Cookie
		org, description, sourceRef string
	}{{readerA, a.ID, "registry A", "registry-a"}, {operatorB, b.ID, "registry B", "registry-b"}} {
		w = do(tc.cookie, http.MethodGet, tc.org, "")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var result struct {
			OrgID  string `json:"org_id"`
			Meters []struct {
				Meter       string `json:"meter"`
				Version     int    `json:"version"`
				Unit        string `json:"unit"`
				Description string `json:"description"`
				SourceKind  string `json:"source_kind"`
				SourceRef   string `json:"source_ref"`
				Boundary    string `json:"boundary"`
			} `json:"meters"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, tc.org, result.OrgID)
		require.Len(t, result.Meters, 1)
		require.Equal(t, []any{"usage.cost", 1, "USD", tc.description, "gateway", tc.sourceRef, "measurement"},
			[]any{result.Meters[0].Meter, result.Meters[0].Version, result.Meters[0].Unit, result.Meters[0].Description, result.Meters[0].SourceKind, result.Meters[0].SourceRef, result.Meters[0].Boundary})
	}
	for _, tc := range []struct {
		cookie            *http.Cookie
		method, org, body string
	}{{readerA, http.MethodPost, a.ID, denied}, {operatorA, http.MethodPost, b.ID, denied}, {operatorA, http.MethodGet, b.ID, ""}} {
		w = do(tc.cookie, tc.method, tc.org, tc.body)
		if tc.cookie == readerA {
			require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			require.Equal(t, "{\"error\":\"insufficient permission for this organization\"}\n", w.Body.String())
		} else {
			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			require.Equal(t, "{\"error\":\"not found\"}\n", w.Body.String())
		}
	}
	require.Equal(t, rowsA, registryMountedRows(t, ctx, pool, a.ID))
	require.Equal(t, rowsB, registryMountedRows(t, ctx, pool, b.ID))
}
