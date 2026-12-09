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

func requireMountedGrantDecision(t *testing.T, store *adminstore.Store, orgID, subjectID string, at time.Time, want bool, reason string) {
	t.Helper()
	allowed, err := store.EvaluatePrincipalDelegation(context.Background(), orgID, "agent", subjectID, adminstore.PermRequestsRead, at)
	require.NoError(t, err)
	require.Equal(t, want, allowed, reason)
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
	_ = dbSweepIdentity(t, pool, store, run+"-foreign", other.ID, string(adminstore.RoleOrgAdmin))
	var otherGrantor, otherRole string
	require.NoError(t, pool.QueryRow(ctx, `SELECT user_id::text, role FROM admin_org_memberships WHERE org_id=$1::uuid`, other.ID).Scan(&otherGrantor, &otherRole))
	require.Equal(t, string(adminstore.RoleOrgAdmin), otherRole)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM principal_delegations WHERE org_id = ANY($1::uuid[])`, []string{org.ID, other.ID})
	})
	foreignGrant, err := store.CreatePrincipalDelegation(ctx, adminstore.PrincipalDelegationCreateParams{
		OrgID: other.ID, GrantorType: adminstore.PrincipalDelegationGrantorAdmin, GrantorID: otherGrantor,
		SubjectType: adminstore.PrincipalDelegationSubjectAgent, SubjectID: otherKey.ID,
		Permissions: []string{string(adminstore.PermRequestsRead)}, TTL: time.Hour,
	}, time.Now().UTC())
	require.NoError(t, err)
	foreignBefore := mountedGrantRows(t, pool, other.ID)
	require.Len(t, foreignBefore, 1)
	foreignRow, ok := foreignBefore[foreignGrant.ID]
	require.True(t, ok)
	require.Equal(t, other.ID, foreignRow.Org)
	require.Equal(t, "admin", foreignRow.GrantorType)
	require.Equal(t, otherGrantor, foreignRow.GrantorID)
	require.Equal(t, "agent", foreignRow.SubjectType)
	require.Equal(t, otherKey.ID, foreignRow.SubjectID)
	require.Equal(t, []string{"requests.read"}, foreignRow.Permissions)
	require.Nil(t, foreignRow.Revoked)
	require.WithinDuration(t, foreignGrant.CreatedAt.Add(time.Hour), foreignRow.Expires, time.Second)
	require.True(t, foreignRow.Expires.After(time.Now()))
	requireMountedGrantDecision(t, store, other.ID, otherKey.ID, time.Now().UTC(), true, "the seeded foreign key has a live grant in its organization")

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
	require.Equal(t, foreignBefore, mountedGrantRows(t, pool, other.ID))
	requireMountedGrantDecision(t, store, org.ID, key.ID, time.Now().UTC(), false, "key alone has no local grant before first issue")
	ids := make([]string, 0, 2)
	var evaluationTime time.Time
	for i := 0; i < 2; i++ {
		preIssue := mountedGrantRows(t, pool, org.ID)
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
		require.Equal(t, foreignBefore, mountedGrantRows(t, pool, other.ID))
		ids = append(ids, response.ID)
		if i == 0 {
			// SQL treats expires_at > now as live; use one fixed instant after creation for all later reads.
			evaluationTime = time.Now().UTC()
			requireMountedGrantDecision(t, store, org.ID, key.ID, evaluationTime, true, "the first local grant allows the key before a duplicate exists")
			allowed, evalErr := store.EvaluatePrincipalDelegation(ctx, other.ID, "agent", key.ID, adminstore.PermRequestsRead, evaluationTime)
			require.NoError(t, evalErr)
			require.False(t, allowed, "a foreign-org grant for another key does not authorize this subject")
		}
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
	requireMountedGrantDecision(t, store, org.ID, key.ID, evaluationTime, true, "the overlapping live grant still authorizes requests.read")
	allowed, err := store.EvaluatePrincipalDelegation(ctx, org.ID, "agent", key.ID, adminstore.PermRequestsPayloads, evaluationTime)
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
	requireMountedGrantDecision(t, store, org.ID, key.ID, evaluationTime, false, "the final revocation denies requests.read")
	allowed, err = store.EvaluatePrincipalDelegation(ctx, org.ID, "agent", key.ID, adminstore.PermRequestsPayloads, evaluationTime)
	require.NoError(t, err)
	require.False(t, allowed, "revocation cannot grant payload access")
	requireMountedGrantDecision(t, store, other.ID, otherKey.ID, evaluationTime, true, "the independent foreign grant remains live after the local final revoke")
	requireMountedGrantDecision(t, store, org.ID, otherKey.ID, evaluationTime, false, "the foreign key is denied in the local organization")
	require.Equal(t, foreignBefore, mountedGrantRows(t, pool, other.ID))
}
