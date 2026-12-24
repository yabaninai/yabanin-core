//go:build integration

package mcpagg

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"github.com/stretchr/testify/require"
)

func TestApprovedRealSQL(t *testing.T) {
	pool := testdb.Postgres(t)
	fx := auth02ChainSeed(t, pool)
	up, calls := approvalRecipient(t, nil)
	ctx := t.Context()
	approvalSQLExec(t, pool, `UPDATE mcp_servers SET url=$1, credential_mode='delegated' WHERE org_id=$2 AND name=$3`, up.URL, fx.orgA, fx.alpha)
	seedApprovalSQLOrgB(t, pool, fx, up.URL)
	for _, org := range []string{fx.orgA, fx.orgB} {
		approvalSQLExec(t, pool, `INSERT INTO tool_policies(org_id,name,subject,server,tool,action) VALUES ($1,'approval-sql','*',$2,'search','allow')`, org, fx.alpha)
	}
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM tool_policies WHERE org_id IN ($1,$2)`, fx.orgA, fx.orgB)
		require.NoError(t, err)
	})
	p := NewProxy(NewStore(pool), approvalTestConfig(up), loopbackAllow(t), nil, nil).
		WithToolGuard(toolpolicy.NewEngine(toolpolicy.NewStore(pool), time.Hour)).WithCredsSource(approvedTestCred())
	req := InvokeRequest{Server: fx.alpha, Tool: "search"}
	idA, idB := Identity{AgentID: fx.childA}, Identity{AgentID: fx.rootForeign}
	bindingA := approvalSQLBinding(t, p, fx.orgA, idA, req)
	bindingB := approvalSQLBinding(t, p, fx.orgB, idB, req)
	t.Run("scope", func(t *testing.T) {
		testApprovalSQLScope(t, pool, fx, p, req, idA, idB)
	})
	t.Run("projection", func(t *testing.T) {
		testApprovalSQLProjection(t, pool, fx, p, req, idA, bindingA)
	})
	bindingA = approvalSQLBinding(t, p, fx.orgA, idA, req)
	t.Run("expiry", func(t *testing.T) {
		testApprovalSQLExpiry(t, pool, fx, p, req, idA, bindingA)
	})
	require.Empty(t, calls())
	_, err := p.InvokeApproved(ctx, fx.orgB, idB, req, bindingB)
	require.NoError(t, err)
	require.Equal(t, []string{"{}"}, calls())
	t.Run("one snapshot", func(t *testing.T) {
		verifyApprovalSnapshot(t, pool, fx, req, idA)
	})
}

type approvalSnapshotPool struct {
	*pgxpool.Pool
	afterRegistry func()
}

type approvalSnapshotTx struct {
	pgx.Tx
	afterRegistry func()
}

func (p approvalSnapshotPool) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := p.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return approvalSnapshotTx{tx, p.afterRegistry}, nil
}

func (tx approvalSnapshotTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := tx.Tx.QueryRow(ctx, sql, args...)
	if sql == `SELECT `+scanCols+` FROM mcp_servers WHERE org_id = $1 AND name = $2 AND enabled` {
		return approvalSnapshotRow{row, tx.afterRegistry}
	}
	return row
}

type approvalSnapshotRow struct {
	pgx.Row
	afterRegistry func()
}

func (r approvalSnapshotRow) Scan(dest ...any) error {
	if err := r.Row.Scan(dest...); err != nil {
		return err
	}
	r.afterRegistry()
	return nil
}

func verifyApprovalSnapshot(t *testing.T, pool *pgxpool.Pool, fx *auth02ChainFixture, req InvokeRequest, id Identity) {
	t.Helper()
	up, calls := approvalRecipient(t, nil)
	approvalSQLExec(t, pool, `UPDATE mcp_servers SET url=$1 WHERE org_id=$2 AND name=$3`, up.URL, fx.orgA, fx.alpha)
	reads := 0
	db := approvalSnapshotPool{pool, func() {
		reads++
		if reads == 3 {
			approvalSQLExec(t, pool, `UPDATE mcp_server_grants SET enabled=false WHERE org_id=$1 AND agent_id=$2 AND server_name=$3`, fx.orgA, fx.rootA, fx.alpha)
			approvalSQLExec(t, pool, `UPDATE tool_policies SET enabled=false WHERE org_id=$1`, fx.orgA)
		}
	}}
	p := NewProxy(NewStore(db), approvalTestConfig(up), loopbackAllow(t), nil, nil).
		WithToolGuard(toolpolicy.NewEngine(toolpolicy.NewStore(pool), time.Hour)).WithCredsSource(approvedTestCred())
	binding := approvalSQLBinding(t, p, fx.orgA, id, req)
	_, err := p.InvokeApproved(t.Context(), fx.orgA, id, req, binding)
	require.NoError(t, err)
	require.Equal(t, 3, reads)
	require.Equal(t, []string{"{}"}, calls())
	_, err = p.InvokeApproved(t.Context(), fx.orgA, id, req, binding)
	requireApprovalCode(t, err, "mcp_approval_stale")
	require.Equal(t, []string{"{}"}, calls())
}

func seedApprovalSQLOrgB(t *testing.T, pool *pgxpool.Pool, fx *auth02ChainFixture, url string) {
	t.Helper()
	approvalSQLExec(t, pool, `UPDATE agent_keys SET parent_id=NULL WHERE id=$1`, fx.rootForeign)
	approvalSQLExec(t, pool, `INSERT INTO mcp_servers(org_id,name,url,enabled,credential_mode) VALUES ($1,$2,$3,true,'delegated')`, fx.orgB, fx.alpha, url)
	approvalSQLExec(t, pool, `INSERT INTO mcp_server_grants(org_id,agent_id,server_name,enabled) VALUES ($1,$2,$3,true)`, fx.orgB, fx.rootForeign, fx.alpha)
}

func testApprovalSQLScope(t *testing.T, pool *pgxpool.Pool, fx *auth02ChainFixture, p *Proxy, req InvokeRequest, idA, idB Identity) {
	t.Helper()
	ctx := t.Context()
	// Use the owner pool so RLS cannot hide a missing policy predicate.
	approvalSQLExec(t, pool, `INSERT INTO mcp_server_grants(org_id,agent_id,server_name,enabled) VALUES ($1,$2,$3,true)`, fx.orgA, fx.rootForeign, fx.alpha)
	assertApprovalSQLDenied(t, p, fx.orgA, idB, req)
	approvalSQLExec(t, pool, `DELETE FROM mcp_server_grants WHERE org_id=$1 AND agent_id=$2 AND server_name=$3`, fx.orgA, fx.rootForeign, fx.alpha)
	approvalSQLExec(t, pool, `UPDATE agent_keys SET parent_id=$1 WHERE id=$2`, fx.rootA, fx.rootForeign)
	approvalSQLExec(t, pool, `INSERT INTO mcp_server_grants(org_id,agent_id,server_name,enabled) VALUES ($1,$2,$3,true)`, fx.orgB, fx.rootA, fx.alpha)
	assertApprovalSQLDenied(t, p, fx.orgB, idB, req)
	approvalSQLExec(t, pool, `UPDATE agent_keys SET parent_id=NULL WHERE id=$1`, fx.rootForeign)
	approvalSQLExec(t, pool, `DELETE FROM mcp_server_grants WHERE org_id=$1 AND agent_id=$2 AND server_name=$3`, fx.orgB, fx.rootA, fx.alpha)
	approvalSQLExec(t, pool, `INSERT INTO mcp_server_grants(org_id,agent_id,server_name,enabled) VALUES ($1,$2,$3,true)`, fx.orgB, fx.childA, fx.alpha)
	approvalSQLBinding(t, p, fx.orgA, idA, req)
	approvalSQLExec(t, pool, `DELETE FROM mcp_server_grants WHERE org_id=$1 AND agent_id=$2 AND server_name=$3`, fx.orgB, fx.childA, fx.alpha)
	approvalSQLExec(t, pool, `UPDATE mcp_servers SET enabled=false WHERE org_id=$1 AND name=$2`, fx.orgA, fx.alpha)
	assertApprovalSQLDenied(t, p, fx.orgA, idA, req)
	approvalSQLExec(t, pool, `UPDATE mcp_servers SET enabled=true WHERE org_id=$1 AND name=$2`, fx.orgA, fx.alpha)
	approvalSQLExec(t, pool, `UPDATE tool_policies SET enabled=false WHERE org_id=$1`, fx.orgA)
	d, err := p.AuthorizeForApproval(ctx, fx.orgA, idA, req)
	require.NoError(t, err)
	require.False(t, d.Allowed)
	approvalSQLExec(t, pool, `UPDATE tool_policies SET enabled=true WHERE org_id=$1`, fx.orgA)
}

func testApprovalSQLProjection(t *testing.T, pool *pgxpool.Pool, fx *auth02ChainFixture, p *Proxy, req InvokeRequest, id Identity, expected ApprovalBinding) {
	t.Helper()
	for _, set := range []string{
		`allowed_tools='["search","extra"]'`, `allowed_actions='["invoke"]'`,
		`updated_at=updated_at + interval '1 second'`, `id=gen_random_uuid()`,
	} {
		approvalSQLExec(t, pool, `UPDATE mcp_server_grants SET `+set+` WHERE org_id=$1 AND agent_id=$2 AND server_name=$3`, fx.orgA, fx.rootA, fx.alpha)
		current := approvalSQLBinding(t, p, fx.orgA, id, req)
		require.NotEqual(t, expected.GrantRef, current.GrantRef, "unbound field: %s", set)
		require.Equal(t, expected.PolicyRevision, current.PolicyRevision)
		_, err := p.InvokeApproved(t.Context(), fx.orgA, id, req, expected)
		requireApprovalCode(t, err, "mcp_approval_stale")
		expected = current
	}
}

func testApprovalSQLExpiry(t *testing.T, pool *pgxpool.Pool, fx *auth02ChainFixture, p *Proxy, req InvokeRequest, id Identity, expected ApprovalBinding) {
	t.Helper()
	for _, agent := range []string{fx.childA, fx.rootA} {
		approvalSQLExec(t, pool, `UPDATE agent_keys SET expires_at=statement_timestamp() WHERE id=$1`, agent)
		_, err := p.InvokeApproved(t.Context(), fx.orgA, id, req, expected)
		requireApprovalCode(t, err, "mcp_approval_stale")
		approvalSQLExec(t, pool, `UPDATE agent_keys SET expires_at=NULL WHERE id=$1`, agent)
		p.WithCredsSource(approvalCredMutation{approvedTestCred(), func() {
			approvalSQLExec(t, pool, `UPDATE agent_keys SET expires_at=statement_timestamp() WHERE id=$1`, agent)
		}})
		_, err = p.InvokeApproved(t.Context(), fx.orgA, id, req, expected)
		requireApprovalCode(t, err, "mcp_approval_stale")
		approvalSQLExec(t, pool, `UPDATE agent_keys SET expires_at=NULL WHERE id=$1`, agent)
		p.WithCredsSource(approvedTestCred())
	}
}

func approvalSQLBinding(t *testing.T, p *Proxy, org string, id Identity, req InvokeRequest) ApprovalBinding {
	t.Helper()
	d, err := p.AuthorizeForApproval(t.Context(), org, id, req)
	require.NoError(t, err)
	require.True(t, d.Allowed)
	return d.Binding
}

func assertApprovalSQLDenied(t *testing.T, p *Proxy, org string, id Identity, req InvokeRequest) {
	t.Helper()
	d, err := p.AuthorizeForApproval(t.Context(), org, id, req)
	require.NoError(t, err)
	require.False(t, d.Allowed)
}

func approvalSQLExec(t *testing.T, pool *pgxpool.Pool, query string, args ...any) {
	t.Helper()
	_, err := pool.Exec(t.Context(), query, args...)
	require.NoError(t, err)
}
