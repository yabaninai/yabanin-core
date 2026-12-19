//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func seedAttemptParent(t *testing.T, pool *pgxpool.Pool, org, request string) (string, int64) {
	t.Helper()
	inv := uuid.NewString()
	_, err := pool.Exec(t.Context(), `INSERT INTO request_admissions (invocation_id,org_id,kind,client_request_id) VALUES ($1,$2,'stream',$3)`, inv, org, request)
	require.NoError(t, err)
	var key int64
	require.NoError(t, pool.QueryRow(t.Context(), `INSERT INTO request_logs (org_id,invocation_id,request_id,home_region,model_requested,model_used,status_code,duration_ms) VALUES ($1,$2,$3,'sg','test','test',200,9) RETURNING id`, org, inv, request).Scan(&key))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM request_logs WHERE id=$1`, key)
		_, _ = pool.Exec(context.Background(), `DELETE FROM request_admissions WHERE invocation_id=$1`, inv)
	})
	return inv, key
}

func mountedAttemptGet(t *testing.T, r http.Handler, cookie *http.Cookie, org, rid string, key int64, cursor string, want int) adminstore.AttemptPage {
	t.Helper()
	url := fmt.Sprintf("/api/organizations/%s/requests/%s/attempts?row_key=%d&limit=2", org, rid, key)
	if cursor != "" {
		url += "&cursor=" + cursor
	}
	req := httptest.NewRequestWithContext(t.Context(), "GET", url, nil)
	req.Host = "dbint.test"
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, want, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var page adminstore.AttemptPage
	if want == 200 {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	} else {
		require.NotContains(t, w.Body.String(), "coverage")
		require.NotContains(t, w.Body.String(), "next_cursor")
	}
	return page
}

func TestMountedRequestAttemptRetentionAndReplay_Postgres(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := t.Context()
	rid := uuid.NewString()
	org, err := store.CreateOrganization(ctx, "Attempt A", "attempt-a-"+rid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(context.Background(), org.ID) })
	other, err := store.CreateOrganization(ctx, "Attempt B", "attempt-b-"+rid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(context.Background(), other.ID) })
	reader := dbSweepIdentity(t, pool, store, rid, org.ID, string(adminstore.RoleReader))
	foreign := dbSweepIdentity(t, pool, store, rid, other.ID, string(adminstore.RoleReader))
	inv, key := seedAttemptParent(t, pool, org.ID, rid)
	sibling, siblingKey := seedAttemptParent(t, pool, org.ID, rid)
	before := mountedAttemptGet(t, router, reader, org.ID, rid, key, "", 200)
	require.Equal(t, "unknown", before.Coverage)
	require.Empty(t, before.Attempts)
	capture := adminstore.AttemptCapture{Dispatched: 3, LifecycleComplete: true}
	end := int64(9)
	for _, n := range []int{3, 1, 2} {
		capture.Records = append(capture.Records, adminstore.AttemptRecord{Ordinal: n, Hop: 1, Pass: n, CandidateID: "primary", Provider: "openai", ModelRequested: "test", Outcome: "executed", EndMS: &end, Termination: "completed"})
	}
	require.NoError(t, store.AppendRequestAttempts(ctx, org.ID, inv, key, capture))
	require.NoError(t, store.AppendRequestAttempts(ctx, org.ID, inv, key, capture))
	require.ErrorIs(t, store.AppendRequestAttempts(ctx, other.ID, inv, key, capture), adminstore.ErrNotFound)
	capture.Records[0].Termination = "client_cancel"
	require.ErrorIs(t, store.AppendRequestAttempts(ctx, org.ID, inv, key, capture), adminstore.ErrAttemptConflict)
	require.NoError(t, store.AppendRequestAttempts(ctx, org.ID, sibling, siblingKey, adminstore.AttemptCapture{LifecycleComplete: true}))
	first := mountedAttemptGet(t, router, reader, org.ID, rid, key, "", 200)
	require.Equal(t, "complete", first.Coverage)
	require.Len(t, first.Attempts, 2)
	require.Equal(t, 1, first.Attempts[0].Ordinal)
	require.Equal(t, 2, first.Attempts[1].Ordinal)
	require.NotEmpty(t, first.NextCursor)
	last := mountedAttemptGet(t, router, reader, org.ID, rid, key, first.NextCursor, 200)
	require.Len(t, last.Attempts, 1)
	require.Equal(t, 3, last.Attempts[0].Ordinal)
	require.Equal(t, "completed", last.Attempts[0].Termination)
	require.Empty(t, last.NextCursor)
	mountedAttemptGet(t, router, reader, org.ID, rid, siblingKey, first.NextCursor, 400)
	mountedAttemptGet(t, router, reader, org.ID, rid, key, uuid.NewString(), 400)
	mountedAttemptGet(t, router, foreign, other.ID, rid, key, first.NextCursor, 404)
	mountedAttemptGet(t, router, foreign, org.ID, rid, key, first.NextCursor, 403)
	mountedAttemptGet(t, router, reader, org.ID, "wrong", key, "", 404)
	for _, access := range []adminstore.RequestPayloadAccess{{Grant: true}, {SubjectType: adminstore.RequestPayloadAgent, AgentID: uuid.NewString(), Delegated: true}} {
		page, err := store.RequestAttempts(adminstore.WithRequestPayloadAccess(ctx, access), org.ID, rid, key, 2, first.NextCursor)
		require.ErrorIs(t, err, adminstore.ErrNotFound)
		require.Nil(t, page)
	}
	requireAttemptPurge(t, pool, org.ID, inv, key)
	mountedAttemptGet(t, router, reader, org.ID, rid, key, first.NextCursor, 404)
	require.ErrorIs(t, store.AppendRequestAttempts(ctx, org.ID, inv, key, capture), adminstore.ErrNotFound)
	survivor := mountedAttemptGet(t, router, reader, org.ID, rid, siblingKey, "", 200)
	require.Equal(t, "complete", survivor.Coverage)
	require.Empty(t, survivor.Attempts)
}

func TestMountedRequestAttemptUnsupportedVersion_Postgres(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	rid := uuid.NewString()
	ctx := t.Context()
	org, err := store.CreateOrganization(ctx, "Attempt version", "attempt-v-"+rid)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(context.Background(), org.ID) })
	reader := dbSweepIdentity(t, pool, store, rid, org.ID, string(adminstore.RoleReader))
	inv, key := seedAttemptParent(t, pool, org.ID, rid)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `INSERT INTO request_attempt_sets (row_key,org_id,invocation_id,schema_version,coverage) VALUES ($1,$2,$3,2,'complete')`, key, org.ID, inv)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO request_attempts (org_id,invocation_id,ordinal,hop,pass,candidate_id,provider,model_requested,outcome,no_send,termination,error_class) VALUES ($1,$2,1,1,1,'primary','test','model','unknown',false,'unknown','')`, org.ID, inv)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	p := mountedAttemptGet(t, h.SetupRouter(), reader, org.ID, rid, key, "", 200)
	require.Equal(t, "unknown", p.Coverage)
	require.Empty(t, p.Attempts)
	require.Empty(t, p.NextCursor)
}

func requireAttemptPurge(t *testing.T, pool *pgxpool.Pool, org, inv string, key int64) {
	t.Helper()
	ctx := t.Context()
	counts := func(sets, rows int) {
		t.Helper()
		var s, r int
		require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM request_attempt_sets WHERE org_id=$1 AND invocation_id=$2),(SELECT count(*) FROM request_attempts WHERE org_id=$1 AND invocation_id=$2)`, org, inv).Scan(&s, &r))
		require.Equal(t, sets, s)
		require.Equal(t, rows, r)
	}
	counts(1, 3)
	_, err := pool.Exec(ctx, `UPDATE request_attempts SET termination='unknown' WHERE invocation_id=$1`, inv)
	require.Error(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `DELETE FROM request_logs WHERE id=$1`, key)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(ctx))
	counts(1, 3)
	_, err = pool.Exec(ctx, `DELETE FROM request_logs WHERE id=$1`, key)
	require.NoError(t, err)
	counts(0, 0)
}
