package policystore

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func policyPackSnapshot(t *testing.T, pool *pgxpool.Pool, org string) PackConfig {
	t.Helper()
	var p PackConfig
	var orgID uuid.UUID
	err := pool.QueryRow(t.Context(), `
		SELECT id, org_id, region, pack_id, config, version, enabled, created_at, updated_at
		FROM policy_packs WHERE org_id = $1::uuid AND region = 'SG' AND enabled = true`, org).
		Scan(&p.ID, &orgID, &p.Region, &p.PackID, &p.Config, &p.Version, &p.Enabled, &p.CreatedAt, &p.UpdatedAt)
	require.NoError(t, err)
	p.OrgID = &orgID
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	return p
}

func assertPolicyPackSnapshot(t *testing.T, want, got PackConfig) {
	t.Helper()
	assert.Equal(t, want.ID, got.ID)
	assert.Equal(t, want.OrgID, got.OrgID)
	assert.Equal(t, want.Region, got.Region)
	assert.Equal(t, want.PackID, got.PackID)
	assert.JSONEq(t, string(want.Config), string(got.Config))
	assert.Equal(t, want.Version, got.Version)
	assert.Equal(t, want.Enabled, got.Enabled)
	assert.Equal(t, time.UTC, got.CreatedAt.Location())
	assert.Equal(t, time.UTC, got.UpdatedAt.Location())
	assert.Equal(t, want.CreatedAt, got.CreatedAt)
	assert.Equal(t, want.UpdatedAt, got.UpdatedAt)
}

func TestUpsertExistingPackSnapshot(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	ctx := t.Context()
	orgID, err := uuid.Parse(orgA)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `UPDATE policy_packs SET version = 7
		WHERE org_id = $1::uuid AND region = 'SG' AND enabled = true`, orgA)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO policy_packs (org_id, region, pack_id, config, enabled)
		VALUES ($1::uuid, 'SG', $2, '{"other":true}'::jsonb, true)`, orgB, token+"-other")
	require.NoError(t, err)
	initial := policyPackSnapshot(t, pool, orgA)
	other := policyPackSnapshot(t, pool, orgB)
	assert.Equal(t, 7, initial.Version)
	store := New(pool)
	empty := uuid.Nil
	for _, id := range []*uuid.UUID{nil, &empty} {
		_, err = store.SaveForOrg(ctx, PackConfig{OrgID: id, Region: "SG", Enabled: true})
		require.ErrorContains(t, err, "organization id")
	}

	for _, input := range []PackConfig{
		{OrgID: &orgID, Region: "SG", PackID: token + "-first", Config: []byte(`{"value":1}`)},
		{OrgID: &orgID, Region: "SG", PackID: token + "-second", Config: []byte(`{"value":2}`), Enabled: true},
	} {
		reply, upsertErr := store.Upsert(ctx, input)
		require.NoError(t, upsertErr)
		stored := policyPackSnapshot(t, pool, orgA)
		assert.Equal(t, initial.ID, stored.ID)
		assert.Equal(t, initial.CreatedAt, stored.CreatedAt)
		assert.Equal(t, &orgID, stored.OrgID)
		assert.Equal(t, input.PackID, stored.PackID)
		assert.JSONEq(t, string(input.Config), string(stored.Config))
		assert.True(t, stored.Enabled)
		assertPolicyPackSnapshot(t, stored, reply)

		got, getErr := store.GetByOrgRegion(ctx, orgA, "SG")
		require.NoError(t, getErr)
		require.NotNil(t, got)
		assertPolicyPackSnapshot(t, stored, *got)
		listed, listErr := store.List(ctx, orgA)
		require.NoError(t, listErr)
		require.Len(t, listed, 1)
		assertPolicyPackSnapshot(t, stored, listed[0])
		assertPolicyPackSnapshot(t, other, policyPackSnapshot(t, pool, orgB))
		var otherCount int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM policy_packs WHERE org_id = $1::uuid`, orgB).Scan(&otherCount))
		assert.Equal(t, 1, otherCount)
	}
}
