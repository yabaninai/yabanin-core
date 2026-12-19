package policystore

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestCreateForOrgExistingAndDisabled(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, _, token := sqlc03fPolicySeed(t, pool)
	orgID := uuid.MustParse(orgA)
	store := New(pool)
	before := policyPackSnapshot(t, pool, orgA)
	disabled, err := readPack(pool.QueryRow(t.Context(), `SELECT `+packFields+`
		FROM policy_packs WHERE org_id = $1 AND region = 'IN' AND NOT enabled`, orgID))
	require.NoError(t, err)

	input := PackConfig{OrgID: &orgID, Region: "SG", PackID: token + "-new", Config: []byte(`{"new":true}`), Enabled: true}
	reply, err := store.CreateForOrg(t.Context(), input)
	require.ErrorIs(t, err, ErrPackExists)
	require.Equal(t, PackConfig{}, reply)
	assertPolicyPackSnapshot(t, before, policyPackSnapshot(t, pool, orgA))

	input.Region = "IN"
	reply, err = store.CreateForOrg(t.Context(), input)
	require.NoError(t, err)
	require.NotEqual(t, disabled.ID, reply.ID)
	require.Equal(t, &orgID, reply.OrgID)
	require.Equal(t, input.Region, reply.Region)
	require.Equal(t, input.PackID, reply.PackID)
	require.JSONEq(t, string(input.Config), string(reply.Config))
	require.True(t, reply.Enabled)
	stored, err := readPack(pool.QueryRow(t.Context(), `SELECT `+packFields+`
		FROM policy_packs WHERE org_id = $1 AND region = 'IN' AND enabled`, orgID))
	require.NoError(t, err)
	assertPolicyPackSnapshot(t, stored, reply)
	stillDisabled, err := readPack(pool.QueryRow(t.Context(), `SELECT `+packFields+`
		FROM policy_packs WHERE id = $1`, disabled.ID))
	require.NoError(t, err)
	assertPolicyPackSnapshot(t, disabled, stillDisabled)
	var count int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM policy_packs WHERE org_id = $1 AND region = 'IN'`, orgID).Scan(&count))
	require.Equal(t, 2, count)
	assertPolicyPackSnapshot(t, before, policyPackSnapshot(t, pool, orgA))
}

type createPackResult struct {
	input PackConfig
	pack  PackConfig
	err   error
}

func TestCreateForOrgConcurrent(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	orgID := uuid.MustParse(orgB)
	before := policyPackSnapshot(t, pool, orgA)
	store := New(pool)
	ctx := t.Context()
	inputs := []PackConfig{
		{OrgID: &orgID, Region: "SG", PackID: token + "-one", Config: []byte(`{"value":1}`), Enabled: true},
		{OrgID: &orgID, Region: "SG", PackID: token + "-two", Config: []byte(`{"value":2}`), Enabled: true},
	}
	start := make(chan struct{})
	results := make(chan createPackResult, len(inputs))
	for _, input := range inputs {
		go func(c PackConfig) {
			<-start
			pack, err := store.CreateForOrg(ctx, c)
			results <- createPackResult{input: c, pack: pack, err: err}
		}(input)
	}
	close(start)
	var winners, losers []createPackResult
	for range inputs {
		result := <-results
		if result.err == nil {
			winners = append(winners, result)
		} else {
			losers = append(losers, result)
		}
	}
	require.Len(t, winners, 1)
	require.Len(t, losers, 1)
	require.ErrorIs(t, losers[0].err, ErrPackExists)
	require.Equal(t, PackConfig{}, losers[0].pack)
	winner := winners[0]
	require.Equal(t, winner.input.PackID, winner.pack.PackID)
	require.JSONEq(t, string(winner.input.Config), string(winner.pack.Config))
	require.Equal(t, &orgID, winner.pack.OrgID)
	require.Equal(t, "SG", winner.pack.Region)
	require.True(t, winner.pack.Enabled)
	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM policy_packs WHERE org_id = $1`, orgID).Scan(&count))
	require.Equal(t, 1, count)
	assertPolicyPackSnapshot(t, winner.pack, policyPackSnapshot(t, pool, orgB))
	assertPolicyPackSnapshot(t, before, policyPackSnapshot(t, pool, orgA))
}

func TestCreateForOrgValidation(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, token := sqlc03fPolicySeed(t, pool)
	orgID := uuid.MustParse(orgB)
	empty := uuid.Nil
	valid := PackConfig{OrgID: &orgID, Region: "SG", PackID: token, Config: []byte(`{}`), Enabled: true}
	cases := []struct {
		name  string
		input PackConfig
	}{
		{"nil organization", PackConfig{Region: "SG", PackID: token, Config: []byte(`{}`), Enabled: true}},
		{"zero organization", PackConfig{OrgID: &empty, Region: "SG", PackID: token, Config: []byte(`{}`), Enabled: true}},
		{"disabled", PackConfig{OrgID: &orgID, Region: "SG", PackID: token, Config: []byte(`{}`)}},
		{"invalid region", PackConfig{OrgID: &orgID, Region: "XX", PackID: token, Config: []byte(`{}`), Enabled: true}},
	}
	before := policyPackSnapshot(t, pool, orgA)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := New(pool).CreateForOrg(t.Context(), tc.input)
			require.Error(t, err)
			require.Equal(t, PackConfig{}, got)
		})
	}
	got, err := New(nil).CreateForOrg(t.Context(), valid)
	require.ErrorIs(t, err, ErrNoDB)
	require.Equal(t, PackConfig{}, got)
	var count int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM policy_packs WHERE org_id = $1`, orgID).Scan(&count))
	require.Zero(t, count)
	assertPolicyPackSnapshot(t, before, policyPackSnapshot(t, pool, orgA))
}
