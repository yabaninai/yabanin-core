package policystore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

const restoreConfig = `{"large":9007199254740993,"nested":{"items":[true,null,"value"]}}`

type restoreResult struct {
	pack PackConfig
	err  error
}

func restoreRowSnapshot(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) string {
	t.Helper()
	var row string
	err := pool.QueryRow(t.Context(), `SELECT row_to_json(p)::text FROM policy_packs p WHERE id = $1`, id).Scan(&row)
	require.NoError(t, err)
	return row
}

func assertRestoreConfig(t *testing.T, pool *pgxpool.Pool, raw []byte) {
	t.Helper()
	var equal bool
	err := pool.QueryRow(t.Context(), `SELECT $1::jsonb = $2::jsonb`, string(raw), restoreConfig).Scan(&equal)
	require.NoError(t, err)
	require.True(t, equal, "config lost data: %s", raw)
}

func assertRestoreStored(t *testing.T, pool *pgxpool.Pool, id, org uuid.UUID, packID string, enabled bool) {
	t.Helper()
	var gotOrg uuid.UUID
	var region, gotPack string
	var version int
	var gotEnabled, exact bool
	err := pool.QueryRow(t.Context(), `SELECT org_id, region, pack_id, version, enabled, config = $2::jsonb
		FROM policy_packs WHERE id = $1`, id, restoreConfig).
		Scan(&gotOrg, &region, &gotPack, &version, &gotEnabled, &exact)
	require.NoError(t, err)
	require.Equal(t, org, gotOrg)
	require.Equal(t, "IN", region)
	require.Equal(t, packID, gotPack)
	require.Equal(t, 8, version)
	require.Equal(t, enabled, gotEnabled)
	require.True(t, exact)
}

func assertRestoreRefusals(t *testing.T, store *Store, orgA, orgB, active, disabled uuid.UUID) {
	t.Helper()
	cases := []struct {
		name   string
		org    uuid.UUID
		region string
		id     uuid.UUID
	}{
		{"active source", orgA, "SG", active},
		{"wrong organization", orgB, "IN", disabled},
		{"wrong region", orgA, "ID", disabled},
		{"invalid region", orgA, "XX", disabled},
		{"zero organization", uuid.Nil, "IN", disabled},
		{"zero source", orgA, "IN", uuid.Nil},
		{"unknown source", orgA, "IN", uuid.New()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := store.RestoreForOrg(t.Context(), tc.org, tc.region, tc.id)
			require.ErrorIs(t, err, ErrPackRestoreUnavailable)
			require.Equal(t, PackConfig{}, got)
		})
	}
	got, err := New(nil).RestoreForOrg(t.Context(), orgA, "IN", disabled)
	require.ErrorIs(t, err, ErrNoDB)
	require.Equal(t, PackConfig{}, got)
}

func concurrentRestore(ctx context.Context, store *Store, org, id uuid.UUID) (restoreResult, restoreResult) {
	start := make(chan struct{})
	results := make(chan restoreResult, 2)
	for range 2 {
		go func() {
			<-start
			pack, err := store.RestoreForOrg(ctx, org, "IN", id)
			results <- restoreResult{pack: pack, err: err}
		}()
	}
	close(start)
	return <-results, <-results
}

func TestRestoreForOrgConcurrent(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	a, b := uuid.MustParse(orgA), uuid.MustParse(orgB)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var disabled, active uuid.UUID
	err := pool.QueryRow(ctx, `UPDATE policy_packs SET version = 8, config = $2::jsonb
		WHERE org_id = $1 AND region = 'IN' AND NOT enabled RETURNING id`, a, restoreConfig).Scan(&disabled)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM policy_packs WHERE org_id = $1 AND region = 'SG' AND enabled`, a).Scan(&active))
	before := restoreRowSnapshot(t, pool, disabled)
	activeBefore := restoreRowSnapshot(t, pool, active)
	store := New(pool)
	assertRestoreRefusals(t, store, a, b, active, disabled)
	require.Equal(t, before, restoreRowSnapshot(t, pool, disabled))
	require.Equal(t, activeBefore, restoreRowSnapshot(t, pool, active))
	first, second := concurrentRestore(ctx, store, a, disabled)
	if first.err != nil {
		first, second = second, first
	}
	require.NoError(t, first.err)
	require.ErrorIs(t, second.err, ErrPackRestoreUnavailable)
	require.Equal(t, PackConfig{}, second.pack)
	require.NotEqual(t, uuid.Nil, first.pack.ID)
	require.NotEqual(t, disabled, first.pack.ID)
	require.Equal(t, &a, first.pack.OrgID)
	require.Equal(t, "IN", first.pack.Region)
	require.Equal(t, token+"-pack", first.pack.PackID)
	require.Equal(t, 8, first.pack.Version)
	require.True(t, first.pack.Enabled)
	assertRestoreConfig(t, pool, first.pack.Config)
	assertRestoreStored(t, pool, disabled, a, token+"-pack", false)
	assertRestoreStored(t, pool, first.pack.ID, a, token+"-pack", true)
	require.Equal(t, before, restoreRowSnapshot(t, pool, disabled))
	restoredBefore := restoreRowSnapshot(t, pool, first.pack.ID)
	got, err := store.RestoreForOrg(ctx, a, "IN", disabled)
	require.ErrorIs(t, err, ErrPackRestoreUnavailable)
	require.Equal(t, PackConfig{}, got)
	require.Equal(t, restoredBefore, restoreRowSnapshot(t, pool, first.pack.ID))
	require.Equal(t, before, restoreRowSnapshot(t, pool, disabled))
	require.Equal(t, activeBefore, restoreRowSnapshot(t, pool, active))
	var countA, countB int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE org_id = $1), count(*) FILTER (WHERE org_id = $2) FROM policy_packs WHERE org_id IN ($1, $2)`, a, b).Scan(&countA, &countB))
	require.Equal(t, 3, countA)
	require.Zero(t, countB)
}
