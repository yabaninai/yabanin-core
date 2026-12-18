package policystore

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestRestoreForOrgRejectsSupersededAfterClockRollback(t *testing.T) {
	pool := testdb.Postgres(t)
	org, _, token := sqlc03fPolicySeed(t, pool)
	ctx := t.Context()
	orgID := uuid.MustParse(org)
	_, err := pool.Exec(ctx, `UPDATE policy_packs SET updated_at = clock_timestamp() + interval '1 hour'
		WHERE org_id = $1 AND region = 'SG' AND enabled`, orgID)
	require.NoError(t, err)
	store := New(pool)
	first := policyPackSnapshot(t, pool, org)
	ok, err := store.DeleteForOrgAt(ctx, orgID, first.ID, first.UpdatedAt)
	require.NoError(t, err)
	require.True(t, ok)

	second, err := store.CreateForOrg(ctx, PackConfig{
		OrgID: &orgID, Region: "SG", PackID: token + "-replacement", Config: []byte(`{"replacement":true}`), Enabled: true,
	})
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)
	ok, err = store.DeleteForOrgAt(ctx, orgID, second.ID, second.UpdatedAt)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, disablePackRow(t, pool, second.ID).UpdatedAt.After(disablePackRow(t, pool, first.ID).UpdatedAt))

	stale, err := store.RestoreForOrg(ctx, orgID, "SG", first.ID)
	require.ErrorIs(t, err, ErrPackRestoreUnavailable)
	assert.Equal(t, PackConfig{}, stale)
	var active int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM policy_packs
		WHERE org_id = $1 AND region = 'SG' AND enabled`, orgID).Scan(&active))
	assert.Zero(t, active, "stale restore must not create an active row")

	restored, err := store.RestoreForOrg(ctx, orgID, "SG", second.ID)
	require.NoError(t, err)
	assert.True(t, restored.Enabled)
	assert.NotEqual(t, second.ID, restored.ID)
	assert.Equal(t, second.PackID, restored.PackID)
	var activeID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM policy_packs
		WHERE org_id = $1 AND region = 'SG' AND enabled`, orgID).Scan(&activeID))
	assert.Equal(t, restored.ID, activeID)
}

func TestRestoreForOrgRejectsTiedHistory(t *testing.T) {
	pool := testdb.Postgres(t)
	org, _, token := sqlc03fPolicySeed(t, pool)
	ctx := t.Context()
	id := uuid.MustParse(org)
	_, err := pool.Exec(ctx, `INSERT INTO policy_packs (org_id, region, pack_id, updated_at, enabled)
		SELECT org_id, region, $2, updated_at, false FROM policy_packs WHERE org_id = $1 AND region = 'IN'`, id, token+"-tie")
	require.NoError(t, err)
	var ids []uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(id) FROM policy_packs WHERE org_id = $1 AND region = 'IN'`, id).Scan(&ids))
	require.Len(t, ids, 2)
	for _, source := range ids {
		_, err := New(pool).RestoreForOrg(ctx, id, "IN", source)
		require.ErrorIs(t, err, ErrPackRestoreUnavailable)
	}
}

func TestRestoreForOrgHonorsAllDisablePaths(t *testing.T) {
	pool := testdb.Postgres(t)
	store := New(pool)
	for _, method := range []string{"save", "org", "region", "id"} {
		t.Run(method, func(t *testing.T) {
			ctx := t.Context()
			org, _, token := sqlc03fPolicySeed(t, pool)
			_, err := pool.Exec(ctx, `UPDATE policy_packs SET updated_at = clock_timestamp() + interval '1 hour'
				WHERE org_id = $1 AND region = 'SG'`, org)
			require.NoError(t, err)
			first := policyPackSnapshot(t, pool, org)
			id := *first.OrgID
			require.NoError(t, store.Delete(ctx, first.ID))
			before := restoreRowSnapshot(t, pool, first.ID)
			second, err := store.CreateForOrg(ctx, PackConfig{
				OrgID: &id, Region: "SG", PackID: token + "-next", Config: []byte(`{}`), Enabled: true,
			})
			require.NoError(t, err)
			switch method {
			case "save":
				second.Enabled = false
				_, err = store.SaveForOrg(ctx, second)
			case "org":
				_, err = store.DeleteForOrg(ctx, id, second.ID)
			case "region":
				err = store.DeletePolicyPack(ctx, org, "SG")
			case "id":
				err = store.Delete(ctx, second.ID)
			}
			require.NoError(t, err)
			require.NoError(t, store.Delete(ctx, first.ID))
			require.Equal(t, before, restoreRowSnapshot(t, pool, first.ID))
			_, err = store.RestoreForOrg(ctx, id, "SG", first.ID)
			require.ErrorIs(t, err, ErrPackRestoreUnavailable)
			got, err := store.RestoreForOrg(ctx, id, "SG", second.ID)
			require.NoError(t, err)
			require.Equal(t, second.PackID, got.PackID)
		})
	}
}
