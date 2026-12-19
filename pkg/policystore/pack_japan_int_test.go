package policystore

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestPolicyPackJapanPersistence(t *testing.T) {
	pool := testdb.Postgres(t)
	orgA, orgB, _ := sqlc03fPolicySeed(t, pool)
	a, b := uuid.MustParse(orgA), uuid.MustParse(orgB)
	store := New(pool)
	ctx := t.Context()

	config := PackConfig{OrgID: &a, Region: "JP", PackID: "jp_appi", Config: json.RawMessage(`{"example":true}`), Enabled: true}
	created, err := store.CreateForOrg(ctx, config)
	require.NoError(t, err)
	deleted, err := store.DeleteForOrg(ctx, b, created.ID)
	require.NoError(t, err)
	require.False(t, deleted)

	config.Enabled = false
	disabled, err := store.SaveForOrg(ctx, config)
	require.NoError(t, err)
	require.Equal(t, created.ID, disabled.ID)
	require.False(t, disabled.Enabled)
	_, err = store.GetByOrgRegion(ctx, orgA, "JP")
	require.ErrorIs(t, err, pgx.ErrNoRows)
	_, err = store.RestoreForOrg(ctx, b, "JP", disabled.ID)
	require.ErrorIs(t, err, ErrPackRestoreUnavailable)

	restored, err := store.RestoreForOrg(ctx, a, "JP", disabled.ID)
	require.NoError(t, err)
	require.NotEqual(t, disabled.ID, restored.ID)
	active, err := store.GetByOrgRegion(ctx, orgA, "JP")
	require.NoError(t, err)
	require.Equal(t, restored.ID, active.ID)
	require.Equal(t, "jp_appi", active.PackID)
	require.JSONEq(t, string(config.Config), string(active.Config))
	_, err = store.GetByOrgRegion(ctx, orgB, "JP")
	require.ErrorIs(t, err, pgx.ErrNoRows)
}
