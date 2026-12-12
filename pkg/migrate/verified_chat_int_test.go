//go:build integration

package migrate

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func TestVerifiedChatRollbackGuard_Integration(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Postgres(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `WITH org AS (
    INSERT INTO organizations(name,slug) VALUES('chat rollback',gen_random_uuid()::text) RETURNING id
 ) INSERT INTO org_custom_models(org_id,model_name,enabled,chat_verified_at)
 SELECT id,'probe-old',true,now() FROM org`)
	require.NoError(t, err)
	down, err := migrationsFS.ReadFile("migrations/0039_verified_chat_routes.down.sql")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(down))
	require.ErrorContains(t, err, "disable verified chat routes")
}
