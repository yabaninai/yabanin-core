package adminstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type visualizerFixtureDB struct{ pgx.Tx }

func (db visualizerFixtureDB) BeginAuditTx(ctx context.Context) (auditTx, error) {
	return db.Begin(ctx)
}

func beginVisualizerFixture(t *testing.T) (pgx.Tx, *Store) {
	t.Helper()
	tx, err := openAdminTestPool(t).Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tx.Rollback(context.WithoutCancel(t.Context()))) })
	return tx, newForTest(visualizerFixtureDB{tx}, newTestLogger(), nil)
}

func insertVisualizerOrg(t *testing.T, tx pgx.Tx, slug string) string {
	t.Helper()
	var org string
	err := tx.QueryRow(t.Context(), `INSERT INTO organizations (name, slug) VALUES ($1, $1) RETURNING id::text`, slug).Scan(&org)
	require.NoError(t, err)
	return org
}

func TestIntegration_ActualRoutingExcludesConfiguredOnlyEdge(t *testing.T) {
	tx, store := beginVisualizerFixture(t)
	ctx := t.Context()
	org := insertVisualizerOrg(t, tx, "viz-actual-edges")
	_, err := tx.Exec(ctx, `INSERT INTO models_registry (model_name, display_name, fallback_model)
		VALUES ('viz-requested', 'Requested', 'viz-unused'), ('viz-unused', 'Unused', NULL),
		       ('viz-served-a', 'Served A', NULL), ('viz-served-b', 'Served B', NULL)`)
	require.NoError(t, err)
	stamp := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	_, err = tx.Exec(ctx, `INSERT INTO request_logs (org_id, model_requested, model_used, status_code, duration_ms, created_at, home_region)
		VALUES ($1, 'viz-requested', 'viz-served-a', 200, 12, $2, 'GLOBAL'),
		       ($1, 'viz-requested', 'viz-served-b', 200, 18, $2, 'GLOBAL'),
		       ($1, '', 'viz-served-a', 200, 21, $2, 'GLOBAL')`, org, stamp)
	require.NoError(t, err)

	configured, err := store.GetRoutingMap(ctx, org)
	require.NoError(t, err)
	var fallback *string
	for _, model := range configured.Models {
		if model.ModelName == "viz-requested" {
			fallback = model.FallbackModel
			break
		}
	}
	require.NotNil(t, fallback)
	require.Equal(t, "viz-unused", *fallback)

	actual, err := store.GetActualRouting(ctx, org, stamp, stamp.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, &RoutingActual{
		Edges: []RoutingActualEdge{
			{From: "viz-requested", To: "viz-served-a", Requests: 1, Share: 0.5},
			{From: "viz-requested", To: "viz-served-b", Requests: 1, Share: 0.5},
		},
		Coverage: RoutingActualCoverage{
			TotalRequests: 3, AttributedRequests: 2, UnattributedRequests: 1, Share: 2.0 / 3.0,
		},
	}, actual)
}

func insertInspectorRow(t *testing.T, tx pgx.Tx, org, owner, invocation, model string, tokens int, content string) int64 {
	t.Helper()
	var key int64
	err := tx.QueryRow(t.Context(), `INSERT INTO request_logs
		(org_id, request_id, user_id, invocation_id, home_region, model_requested, model_used,
		 status_code, duration_ms, tokens_in, response)
		VALUES ($1, 'viz-shared', $2, $3, 'GLOBAL', 'viz-requested', $4, 200, 18, $5,
		        jsonb_build_object('v', 1, 'kind', 'model_response', 'status', 'complete', 'content', $6::text))
		RETURNING id`, org, owner, invocation, model, tokens, content).Scan(&key)
	require.NoError(t, err)
	return key
}

func TestIntegration_RequestInspectorBindsOnlyVisibleRowEvidence(t *testing.T) {
	const (
		owner            = "11111111-1111-4111-8111-111111111111"
		otherOwner       = "22222222-2222-4222-8222-222222222222"
		pickedInvocation = "33333333-3333-4333-8333-333333333333"
		hiddenInvocation = "44444444-4444-4444-8444-444444444444"
	)
	tx, store := beginVisualizerFixture(t)
	org := insertVisualizerOrg(t, tx, "viz-inspector-org")
	foreign := insertVisualizerOrg(t, tx, "viz-inspector-foreign")
	hiddenKey := insertInspectorRow(t, tx, org, otherOwner, hiddenInvocation, "hidden-model", 19, "hidden response")
	pickedKey := insertInspectorRow(t, tx, org, owner, pickedInvocation, "picked-model", 7, "picked response")
	foreignKey := insertInspectorRow(t, tx, foreign, owner, "55555555-5555-4555-8555-555555555555", "foreign-model", 31, "foreign response")
	seedInspectorToolEvidence(t, tx, org, pickedInvocation, hiddenInvocation)

	rows, total, err := store.ListRequests(t.Context(), RequestListFilters{OrgID: org, RequestID: "viz-shared", OwnerUserID: owner})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, rows, 1)
	require.Equal(t, pickedKey, rows[0].RowKey)

	ctx := WithRequestPayloadAccess(t.Context(), RequestPayloadAccess{UserID: owner})
	picked, err := store.GetRequestDetailRowInCorrelation(ctx, org, rows[0].RequestID, rows[0].RowKey)
	require.NoError(t, err)
	require.Equal(t, "viz-shared", picked.RequestID)
	require.Equal(t, org, picked.OrgID)
	require.Equal(t, "picked-model", picked.ModelUsed)
	require.Equal(t, int64(7), picked.TokensIn)
	require.Equal(t, &RequestResponseView{Content: "picked response", Status: "complete"}, picked.ResponseView)
	require.Equal(t, []RequestToolCall{{ToolName: "picked-tool"}}, picked.ToolCalls)
	require.Len(t, picked.ToolCallInvocations, 1)
	call := picked.ToolCallInvocations[0]
	require.Equal(t, "picked-tool", call.ToolName)
	require.Equal(t, 1, call.Seq)
	require.NotNil(t, call.CallID)
	require.Equal(t, "picked-call", *call.CallID)
	require.Equal(t, map[string]any{"limit": float64(7)}, decodeReaderArgs(t, call.Arguments))

	for _, key := range []int64{hiddenKey, foreignKey} {
		detail, err := store.GetRequestDetailRowInCorrelation(ctx, org, "viz-shared", key)
		require.ErrorIs(t, err, ErrNotFound, "key %d", key)
		require.Nil(t, detail, "key %d", key)
	}
}

func seedInspectorToolEvidence(t *testing.T, tx pgx.Tx, org, picked, hidden string) {
	t.Helper()
	_, err := tx.Exec(t.Context(), `INSERT INTO tool_calls (org_id, request_id, invocation_id, tool_name)
		VALUES ($1, 'viz-shared', $2, 'picked-tool'), ($1, 'viz-shared', $3, 'hidden-tool'),
		       ($1, 'viz-shared', NULL, 'unattributed-tool')`, org, picked, hidden)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO tool_call_invocations (org_id, request_id, invocation_id, seq, call_id, tool_name, arguments)
		VALUES ($1, 'viz-shared', $2, 1, 'picked-call', 'picked-tool', '{"limit":7}'),
		       ($1, 'viz-shared', $3, 1, 'hidden-call', 'hidden-tool', '{"limit":19}'),
		       ($1, 'viz-shared', NULL, 2, 'unattributed-call', 'unattributed-tool', '{}')`, org, picked, hidden)
	require.NoError(t, err)
}
