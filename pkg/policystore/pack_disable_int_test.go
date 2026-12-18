package policystore

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func disablePackSnapshot(t *testing.T, pool *pgxpool.Pool, orgs []string, exclude uuid.UUID) string {
	t.Helper()
	var snapshot string
	err := pool.QueryRow(t.Context(), `
		SELECT COALESCE(jsonb_agg(to_jsonb(p) ORDER BY id), '[]'::jsonb)::text
		FROM policy_packs p WHERE org_id::text = ANY($1) AND id <> $2`, orgs, exclude).Scan(&snapshot)
	require.NoError(t, err)
	return snapshot
}

func disablePackRow(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) PackConfig {
	t.Helper()
	row, err := readPack(pool.QueryRow(t.Context(), `SELECT `+packFields+` FROM policy_packs WHERE id = $1`, id))
	require.NoError(t, err)
	return row
}

func disablePackOtherScope(t *testing.T, pool *pgxpool.Pool, org, token string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO policy_packs (org_id, region, pack_id, config, enabled)
		VALUES ($1::uuid, 'SG', $2, '{"other":true}'::jsonb, true)`, org, token+"-other")
	require.NoError(t, err)
}

func assertDisabledPack(t *testing.T, pool *pgxpool.Pool, before PackConfig) {
	t.Helper()
	after := disablePackRow(t, pool, before.ID)
	require.False(t, after.Enabled)
	require.False(t, after.UpdatedAt.Before(before.UpdatedAt))
	before.Enabled = false
	before.UpdatedAt = after.UpdatedAt
	assertPolicyPackSnapshot(t, before, after)
}

func TestDeleteForOrgAtRejectsMismatches(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	disablePackOtherScope(t, pool, orgB, token)
	active := policyPackSnapshot(t, pool, orgA)
	disabled, err := readPack(pool.QueryRow(t.Context(), `SELECT `+packFields+`
		FROM policy_packs WHERE org_id = $1::uuid AND region = 'IN' AND NOT enabled`, orgA))
	require.NoError(t, err)
	orgID := uuid.MustParse(orgA)
	cases := []struct {
		name string
		org  uuid.UUID
		id   uuid.UUID
		at   time.Time
	}{
		{"stale", orgID, active.ID, active.UpdatedAt.Add(-time.Microsecond)},
		{"sub-microsecond mismatch", orgID, active.ID, active.UpdatedAt.Add(time.Nanosecond)},
		{"wrong organization", uuid.MustParse(orgB), active.ID, active.UpdatedAt},
		{"wrong ID", orgID, uuid.New(), active.UpdatedAt},
		{"disabled", orgID, disabled.ID, disabled.UpdatedAt},
		{"missing timestamp", orgID, active.ID, time.Time{}},
	}
	orgs := []string{orgA, orgB}
	before := disablePackSnapshot(t, pool, orgs, uuid.Nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, deleteErr := New(pool).DeleteForOrgAt(t.Context(), tc.org, tc.id, tc.at)
			require.NoError(t, deleteErr)
			require.False(t, got)
			require.Equal(t, before, disablePackSnapshot(t, pool, orgs, uuid.Nil))
		})
	}
}

func TestDeleteForOrgAtSameInstantDifferentOffset(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	disablePackOtherScope(t, pool, orgB, token)
	active := policyPackSnapshot(t, pool, orgA)
	orgs := []string{orgA, orgB}
	other := disablePackSnapshot(t, pool, orgs, active.ID)
	at := active.UpdatedAt.In(time.FixedZone("offset", 5*60*60+30*60))
	require.True(t, at.Equal(active.UpdatedAt))
	require.NotEqual(t, at.Location(), active.UpdatedAt.Location())
	got, err := New(pool).DeleteForOrgAt(t.Context(), uuid.MustParse(orgA), active.ID, at)
	require.NoError(t, err)
	require.True(t, got)
	assertDisabledPack(t, pool, active)
	require.Equal(t, other, disablePackSnapshot(t, pool, orgs, active.ID))
}

type disablePackResult struct {
	disabled bool
	err      error
}

func TestDeleteForOrgAtConcurrent(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	disablePackOtherScope(t, pool, orgB, token)
	active := policyPackSnapshot(t, pool, orgA)
	orgs := []string{orgA, orgB}
	other := disablePackSnapshot(t, pool, orgs, active.ID)
	store, ctx, orgID := New(pool), t.Context(), uuid.MustParse(orgA)
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make(chan disablePackResult, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			<-start
			got, err := store.DeleteForOrgAt(ctx, orgID, active.ID, active.UpdatedAt)
			results <- disablePackResult{disabled: got, err: err}
		}()
	}
	<-ready
	<-ready
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.NotEqual(t, first.disabled, second.disabled)
	assertDisabledPack(t, pool, active)
	require.Equal(t, other, disablePackSnapshot(t, pool, orgs, active.ID))
}

func TestDeleteForOrgAtNoDB(t *testing.T) {
	got, err := New(nil).DeleteForOrgAt(t.Context(), uuid.New(), uuid.New(), time.Now())
	require.ErrorIs(t, err, ErrNoDB)
	require.False(t, got)
}

func TestDeleteForOrgAtAfterClockRollback(t *testing.T) {
	pool := testdb.Postgres(t)
	org, _, _ := sqlc03fPolicySeed(t, pool)
	ctx := t.Context()
	_, err := pool.Exec(ctx, "UPDATE policy_packs SET updated_at = clock_timestamp() + interval '1 hour' WHERE org_id=$1 AND enabled", org)
	require.NoError(t, err)
	store := New(pool)
	initial := policyPackSnapshot(t, pool, org)
	current, err := store.SaveForOrg(ctx, initial)
	require.NoError(t, err)
	require.Equal(t, initial.UpdatedAt.Add(time.Microsecond), current.UpdatedAt)
	ok, err := store.DeleteForOrgAt(ctx, *initial.OrgID, initial.ID, initial.UpdatedAt)
	require.NoError(t, err)
	require.False(t, ok)
	assertPolicyPackSnapshot(t, current, policyPackSnapshot(t, pool, org))
}
