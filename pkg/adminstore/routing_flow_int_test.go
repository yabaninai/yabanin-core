package adminstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type routingFlowFixtureDB struct{ pgx.Tx }

func (db routingFlowFixtureDB) BeginAuditTx(ctx context.Context) (auditTx, error) {
	return db.Begin(ctx)
}

func routingFlowFixtureStore(t *testing.T) *Store {
	t.Helper()
	tx, err := openAdminTestPool(t).Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		assert.NoError(t, tx.Rollback(ctx))
	})
	return &Store{db: routingFlowFixtureDB{tx}}
}

func newRoutingFlowOrg(t *testing.T, store *Store) string {
	t.Helper()
	name := "flow-" + uuid.NewString()
	var org string
	require.NoError(t, store.db.QueryRow(t.Context(), `
		INSERT INTO organizations (name, slug) VALUES ($1, $1) RETURNING id::text`, name).Scan(&org))
	return org
}

type flowLogFixture struct {
	org, admissionOrg, kind, eventType string
	requested, used, shadow, cache     string
	created, resolved                  time.Time
	status, attempts, retries          int
}

func insertRoutingFlowLog(t *testing.T, store *Store, f flowLogFixture) {
	t.Helper()
	var inv string
	if f.kind != "" {
		inv = uuid.NewString()
		_, err := store.db.Exec(t.Context(), `
			INSERT INTO request_admissions (invocation_id, org_id, kind, client_request_id, state, admitted_at, resolved_at)
			VALUES ($1, $2, $3, 'shared', 'reconciled', $4, $5)`, inv, f.admissionOrg, f.kind, f.created.Add(-time.Second), f.resolved)
		require.NoError(t, err)
		_, err = store.db.Exec(t.Context(), `
			INSERT INTO request_terminal_facts (invocation_id, org_id, kind, event, committed_at)
			VALUES ($1, $2, $3, jsonb_build_object('event_type', $4::text), $5)`, inv, f.admissionOrg, f.kind, f.eventType, f.created)
		require.NoError(t, err)
	}
	_, err := store.db.Exec(t.Context(), `
		INSERT INTO request_logs (org_id, invocation_id, request_id, model_requested, model_used,
		    status_code, duration_ms, home_region, created_at, endpoint, ab_group, cache_hit_type, cost_status, attempt_count, retry_count)
		VALUES ($1::uuid, NULLIF($2::text, '')::uuid, 'shared', $3, $4, $5, 0, 'GLOBAL', $6,
		    'chat.completions', NULLIF($7, ''), NULLIF($8::text, ''),
		    CASE WHEN $8::text = '' THEN 'legacy' ELSE 'cache_hit' END, $9, $10)`,
		f.org, inv, f.requested, f.used, f.status, f.created, f.shadow, f.cache, f.attempts, f.retries)
	require.NoError(t, err)
}

func seedRoutingFlowLogs(t *testing.T, store *Store, q RoutingFlowQuery, foreign string) {
	t.Helper()
	org, start, end := q.OrgID, q.From, q.To
	resolved := start.Add(time.Minute)
	for _, f := range []flowLogFixture{
		{org, org, "chat", "request.completed", "asked", "used", "", "", start, resolved, 200, 1, 2},
		{org, org, "stream", "request.failed", "asked", "used", "", "", start, resolved, 502, 2, 0},
		{org, org, "judge", "request.completed", "asked", "judge-model", "", "", start, resolved, 200, 1, 0},
		{org, "", "", "", "asked", "", "", "", start, time.Time{}, 429, 1, 0},
		{org, "", "", "", "asked", "deleted-model", "", "", start, time.Time{}, 200, 1, 0},
		{org, "", "", "", "asked", "used", "", "exact", start, time.Time{}, 200, 1, 0},
		{org, org, "chat", "request.completed", "asked", "used", "", "", start, end, 200, 1, 0},
		{org, foreign, "chat", "request.completed", "asked", "foreign-binding", "", "", start, resolved, 200, 1, 0},
		{org, org, "shadow", "request.shadow_completed", "asked", "shadow-model", "shadow", "", start, resolved, 200, 1, 0},
		{org, org, "chat", "request.completed", "asked", "outside", "", "", end, end.Add(time.Minute), 200, 1, 0},
		{foreign, foreign, "chat", "request.completed", "asked", "used", "", "", start, resolved, 200, 1, 0},
	} {
		insertRoutingFlowLog(t, store, f)
	}
}

func TestRoutingFlowPostgresAttributionAndPaging(t *testing.T) {
	store := routingFlowFixtureStore(t)
	start := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	q := RoutingFlowQuery{OrgID: newRoutingFlowOrg(t, store), From: start, To: start.Add(time.Hour), Limit: 1}
	seedRoutingFlowLogs(t, store, q, newRoutingFlowOrg(t, store))
	page, err := store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, RoutingFlowCounts{8, 2, 6}, page.Coverage.RoutingFlowCounts)
	assert.Equal(t, RoutingFlowCounts{2, 2, 0}, page.Rows[0].RoutingFlowCounts)
	assert.Equal(t, "client_terminal", page.Rows[0].Attribution)
	assert.Equal(t, new("asked"), page.Rows[0].RequestedModel)
	assert.Equal(t, new("used"), page.Rows[0].UsedModel)
	require.NotNil(t, page.NextOffset)
	assert.Equal(t, int64(1), *page.NextOffset)

	q.Limit, q.Offset = 200, *page.NextOffset
	page, err = store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, RoutingFlowCounts{8, 2, 6}, page.Coverage.RoutingFlowCounts)
	assertGapRows(t, page.Rows)
	assert.Nil(t, page.NextOffset)

	q.Offset = 100
	page, err = store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, RoutingFlowCounts{8, 2, 6}, page.Coverage.RoutingFlowCounts)
	assert.Empty(t, page.Rows)
}

func assertGapRows(t *testing.T, rows []RoutingFlowRow) {
	t.Helper()
	type gap struct {
		attribution string
		used        *string
	}
	var gaps []gap
	for _, row := range rows {
		gaps = append(gaps, gap{row.Attribution, row.UsedModel})
		assert.Equal(t, RoutingFlowCounts{1, 0, 1}, row.RoutingFlowCounts)
		assert.Nil(t, row.Provider)
	}
	assert.Equal(t, []gap{
		{"unlinked", new("deleted-model")}, {"unlinked", new("foreign-binding")}, {"judge", new("judge-model")},
		{"cache", new("used")}, {"late", new("used")}, {"terminal_unknown", nil},
	}, gaps)
}

func TestRoutingFlowPostgresFiltersDoNotInventConfiguredEdges(t *testing.T) {
	store := routingFlowFixtureStore(t)
	start := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	q := RoutingFlowQuery{OrgID: newRoutingFlowOrg(t, store), From: start, To: start.Add(time.Hour), Limit: 50,
		Route: "chat.completions", RequestedModel: "asked", UsedModel: "used"}
	seedRoutingFlowLogs(t, store, q, newRoutingFlowOrg(t, store))
	page, err := store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, page.Rows, 3)
	assert.Equal(t, RoutingFlowCounts{4, 2, 2}, page.Coverage.RoutingFlowCounts)
	assert.Nil(t, page.Rows[0].Provider)

	q.Route, q.RequestedModel, q.UsedModel = "", "", ""
	before, err := store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	configuredOnly := "unused-" + uuid.NewString()
	_, err = store.db.Exec(t.Context(), `INSERT INTO models_registry (model_name, display_name) VALUES ($1, $1)`, configuredOnly)
	require.NoError(t, err)
	_, err = store.db.Exec(t.Context(), `INSERT INTO model_aliases (alias, target_model) VALUES ($1 || '-alias', $1)`, configuredOnly)
	require.NoError(t, err)
	page, err = store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, before, page)

	q.UsedModel = configuredOnly
	page, err = store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	assert.Empty(t, page.Rows)
	assert.Equal(t, RoutingFlowCounts{}, page.Coverage.RoutingFlowCounts)
}

func TestRoutingFlowPostgresStopsAtHardPageLimit(t *testing.T) {
	store := routingFlowFixtureStore(t)
	start := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	q := RoutingFlowQuery{OrgID: newRoutingFlowOrg(t, store), From: start, To: start.Add(time.Hour), Limit: 200, AgentID: uuid.NewString()}
	_, err := store.db.Exec(t.Context(), `
		INSERT INTO request_logs (org_id, created_at, agent_id, model_requested, model_used, status_code, duration_ms, home_region)
		SELECT $1::uuid, $2, $3::uuid, 'asked', 'target-' || lpad(i::text, 3, '0'), 200, 0, 'GLOBAL'
		FROM generate_series(1, 201) AS s(i)`, q.OrgID, start, q.AgentID)
	require.NoError(t, err)
	page, err := store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, page.Rows, 200)
	assert.Equal(t, RoutingFlowCounts{201, 0, 201}, page.Coverage.RoutingFlowCounts)
	assert.Equal(t, new("target-200"), page.Rows[199].UsedModel)
	require.NotNil(t, page.NextOffset)
	q.Offset = *page.NextOffset
	page, err = store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	assert.Equal(t, new("target-201"), page.Rows[0].UsedModel)
	assert.Equal(t, new(q.AgentID), page.Rows[0].AgentID)
	assert.Nil(t, page.NextOffset)

	q.Offset, q.AgentID = 0, uuid.NewString()
	page, err = store.GetRoutingFlow(t.Context(), q)
	require.NoError(t, err)
	assert.Empty(t, page.Rows)
}
