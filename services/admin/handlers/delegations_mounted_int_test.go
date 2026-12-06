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

type mountedGrantRow struct {
	ID, Org, GrantorType, GrantorID, SubjectType, SubjectID string
	Permissions                                             []string
	Created, Expires                                        time.Time
	Revoked                                                 *time.Time
}

func mountedGrantRows(t *testing.T, pool *pgxpool.Pool, org string) map[string]mountedGrantRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT id::text, org_id::text, grantor_type, grantor_id::text,
		subject_type, subject_id::text, permissions, created_at, expires_at, revoked_at
		FROM principal_delegations WHERE org_id = $1::uuid`, org)
	require.NoError(t, err)
	defer rows.Close()
	result := make(map[string]mountedGrantRow)
	for rows.Next() {
		var row mountedGrantRow
		require.NoError(t, rows.Scan(&row.ID, &row.Org, &row.GrantorType, &row.GrantorID,
			&row.SubjectType, &row.SubjectID, &row.Permissions, &row.Created, &row.Expires, &row.Revoked))
		result[row.ID] = row
	}
	require.NoError(t, rows.Err())
	return result
}

func TestMountedPrincipalGrantLifecycleRealPostgres(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, "grant org "+run, "grant-a-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, org.ID) })
	other, err := store.CreateOrganization(ctx, "grant other "+run, "grant-b-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, other.ID) })
	cookie := dbSweepIdentity(t, pool, store, run, org.ID, string(adminstore.RoleOrgAdmin))
	var grantor string
	require.NoError(t, pool.QueryRow(ctx, `SELECT user_id::text FROM admin_org_memberships WHERE org_id=$1::uuid`, org.ID).Scan(&grantor))
	key, err := store.CreateAgentKey(ctx, "grant-hash-"+run, "grant subject", org.ID)
	require.NoError(t, err)
	otherKey, err := store.CreateAgentKey(ctx, "grant-other-hash-"+run, "grant subject", other.ID)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM principal_delegations WHERE org_id = ANY($1::uuid[])`, []string{org.ID, other.ID})
	})

	do := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		const csrf = "grant-test-csrf"
		req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	issue := func(orgID, keyID string) *httptest.ResponseRecorder {
		t.Helper()
		return do("/api/agent-keys/"+keyID+"/delegations?org_id="+orgID,
			fmt.Sprintf(`{"org_id":%q,"permissions":["requests.read"],"ttl_seconds":3600}`, orgID))
	}
	require.Empty(t, mountedGrantRows(t, pool, org.ID))
	require.Empty(t, mountedGrantRows(t, pool, other.ID))
	ids := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		preIssue := mountedGrantRows(t, pool, org.ID)
		foreignPreIssue := mountedGrantRows(t, pool, other.ID)
		w := issue(org.ID, key.ID)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
		var response struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		require.NotEmpty(t, response.ID)
		postIssue := mountedGrantRows(t, pool, org.ID)
		require.Len(t, postIssue, len(preIssue)+1)
		require.NotContains(t, preIssue, response.ID)
		require.Contains(t, postIssue, response.ID)
		delete(postIssue, response.ID)
		require.Equal(t, preIssue, postIssue)
		require.Equal(t, foreignPreIssue, mountedGrantRows(t, pool, other.ID))
		ids = append(ids, response.ID)
	}
	require.NotEqual(t, ids[0], ids[1])
	before := mountedGrantRows(t, pool, org.ID)
	require.Len(t, before, 2)
	for _, id := range ids {
		row, ok := before[id]
		require.True(t, ok)
		require.Equal(t, org.ID, row.Org)
		require.Equal(t, "admin", row.GrantorType)
		require.Equal(t, grantor, row.GrantorID)
		require.Equal(t, "agent", row.SubjectType)
		require.Equal(t, key.ID, row.SubjectID)
		require.Equal(t, []string{"requests.read"}, row.Permissions)
		require.Nil(t, row.Revoked)
		require.WithinDuration(t, row.Created.Add(time.Hour), row.Expires, time.Second)
		require.True(t, row.Expires.After(time.Now()))
	}
	foreignBefore := mountedGrantRows(t, pool, other.ID)
	w := issue(other.ID, otherKey.ID)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Equal(t, before, mountedGrantRows(t, pool, org.ID))
	require.Equal(t, foreignBefore, mountedGrantRows(t, pool, other.ID))
	w = do("/api/agent-keys/"+key.ID+"/delegations/"+ids[0]+"/revoke?org_id="+org.ID, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	after := mountedGrantRows(t, pool, org.ID)
	require.Len(t, after, 2)
	require.Equal(t, before[ids[1]], after[ids[1]])
	revoked := after[ids[0]]
	require.NotNil(t, revoked.Revoked)
	revoked.Revoked = nil
	require.Equal(t, before[ids[0]], revoked)
	require.Equal(t, foreignBefore, mountedGrantRows(t, pool, other.ID))
	allowed, err := store.EvaluatePrincipalDelegation(ctx, org.ID, "agent", key.ID, adminstore.PermRequestsRead, time.Now().UTC())
	require.NoError(t, err)
	require.True(t, allowed, "the overlapping live grant still authorizes requests.read")
	allowed, err = store.EvaluatePrincipalDelegation(ctx, org.ID, "agent", key.ID, adminstore.PermRequestsPayloads, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, allowed, "metadata grants do not authorize payloads")
	allowed, err = store.EvaluatePrincipalDelegation(ctx, other.ID, "agent", key.ID, adminstore.PermRequestsRead, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, allowed, "the grant does not authorize the foreign organization")
	w = do("/api/agent-keys/"+key.ID+"/delegations/"+ids[1]+"/revoke?org_id="+org.ID, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	final := mountedGrantRows(t, pool, org.ID)
	require.Len(t, final, 2)
	require.Equal(t, after[ids[0]], final[ids[0]])
	last := final[ids[1]]
	require.NotNil(t, last.Revoked)
	last.Revoked = nil
	require.Equal(t, after[ids[1]], last)
	require.Equal(t, foreignBefore, mountedGrantRows(t, pool, other.ID))
	allowed, err = store.EvaluatePrincipalDelegation(ctx, org.ID, "agent", key.ID, adminstore.PermRequestsRead, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, allowed, "the final revocation denies requests.read")
	allowed, err = store.EvaluatePrincipalDelegation(ctx, org.ID, "agent", key.ID, adminstore.PermRequestsPayloads, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, allowed, "revocation cannot grant payload access")
	allowed, err = store.EvaluatePrincipalDelegation(ctx, other.ID, "agent", key.ID, adminstore.PermRequestsRead, time.Now().UTC())
	require.NoError(t, err)
	require.False(t, allowed, "foreign organization remains denied")
}
