package adminstore

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/reireirei/yabanin/pkg/encryption"
	"github.com/reireirei/yabanin/pkg/policy"
	asiapacks "github.com/reireirei/yabanin/pkg/policy/asia_packs"
	"github.com/stretchr/testify/require"
)

func TestVerifiedChatRevisionAndIsolation_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	ctx := context.Background()
	enc := encryption.MustNew(encryption.EncodeKey())
	store := New(pool, slog.Default(), enc)
	org, other := seedByokOrg(t, pool, "chat"), seedByokOrg(t, pool, "chat-other")
	name := "new-" + uuid.NewString()
	route := OrgCustomModel{OrgID: org, ModelName: name, Provider: "openai", UpstreamURL: "https://example.test", UpstreamAPIKey: "fixture-first"}
	rev, err := store.ChatRevision(ctx, org, name)
	require.NoError(t, err)
	require.Zero(t, rev)
	rev, err = store.ActivateVerifiedChat(ctx, route)
	require.NoError(t, err)
	require.Equal(t, 1, rev)
	_, err = store.ActivateVerifiedChat(ctx, route)
	require.ErrorIs(t, err, ErrChatRevision)
	m, err := store.VerifiedChat(ctx, other, name)
	require.NoError(t, err)
	require.Empty(t, m.ModelName)
	rows, err := store.ListOrgCustomModels(ctx, org)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Empty(t, rows[0].UpstreamAPIKey)
	require.NotNil(t, rows[0].ChatVerifiedAt)
	var stored string
	require.NoError(t, pool.QueryRow(ctx, `SELECT upstream_api_key FROM org_custom_models WHERE org_id=$1::uuid AND model_name=$2`, org, name).Scan(&stored))
	require.True(t, encryption.IsEncrypted(stored))
	route.KeyVersion, route.UpstreamAPIKey = 1, "fixture-replacement"
	rev, err = store.ActivateVerifiedChat(ctx, route)
	require.NoError(t, err)
	require.Equal(t, 2, rev)
	require.ErrorIs(t, store.DisableVerifiedChat(ctx, org, name, 1), ErrChatRevision)
	m, err = store.VerifiedChat(ctx, org, name)
	require.NoError(t, err)
	require.Equal(t, route.UpstreamAPIKey, m.UpstreamAPIKey)
	require.NoError(t, store.DisableVerifiedChat(ctx, org, name, rev))
	route.KeyVersion = rev
	_, err = store.ActivateVerifiedChat(ctx, route)
	require.ErrorIs(t, err, ErrChatRevision)
	m, err = store.VerifiedChat(ctx, org, name)
	require.NoError(t, err)
	require.Empty(t, m.ModelName)
}

func TestVerifiedChatDisabledLocalNameWins_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	ctx := context.Background()
	store := New(pool, slog.Default(), encryption.MustNew(encryption.EncodeKey()))
	org := seedByokOrg(t, pool, "chat-alias")
	name, alias := "text-"+uuid.NewString(), "alias-"+uuid.NewString()
	_, err := store.CreateModel(ctx, name, name, "easy", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteModel(ctx, name) })
	require.NoError(t, store.UpdateModelEnabled(ctx, name, true))
	_, err = store.CreateModelAlias(ctx, alias, name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteModelAlias(ctx, alias) })
	expected := ModelAlias{Alias: alias, TargetModel: name}
	aliases, err := store.ChatAliases(ctx, org)
	require.NoError(t, err)
	require.Contains(t, aliases, expected)
	require.NoError(t, store.UpdateModelEnabled(ctx, name, false))
	aliases, err = store.ChatAliases(ctx, org)
	require.NoError(t, err)
	require.NotContains(t, aliases, expected)
	require.NoError(t, store.UpdateModelEnabled(ctx, name, true))
	_, err = store.CreateOrgCustomModel(ctx, org, alias, OrgCustomModelParams{Enabled: ptr(false)})
	require.NoError(t, err)
	aliases, err = store.ChatAliases(ctx, org)
	require.NoError(t, err)
	require.NotContains(t, aliases, expected)
}

func TestVerifiedChatReplacementDropsRegion_Integration(t *testing.T) {
	ctx := t.Context()
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), encryption.MustNew(encryption.EncodeKey()))
	org := seedByokOrg(t, pool, "chat-region")
	name := "text-" + uuid.NewString()
	region, provider := "SG", "openai"
	url, key := "https://regional.example.test", "fixture-original"
	old, err := store.CreateOrgCustomModel(ctx, org, name, OrgCustomModelParams{
		Region: &region, Provider: &provider, UpstreamURL: &url, UpstreamAPIKey: &key,
	})
	require.NoError(t, err)
	assets, err := filepath.Abs("../../packs/residency")
	require.NoError(t, err)
	t.Setenv("YABANIN_RESIDENCY_ASSETS", assets)
	pack := asiapacks.NewSingaporePack()
	check := func(row OrgCustomModel) policy.Decision {
		return pack.Evaluate(ctx, policy.EvalContext{
			ModelRegion: policy.Region(row.Region), UpstreamFamily: row.Provider,
		}, nil)
	}
	require.True(t, check(old).Allowed)
	_, err = store.ActivateVerifiedChat(ctx, OrgCustomModel{
		OrgID: org, ModelName: name, Provider: provider, KeyVersion: old.KeyVersion,
		UpstreamURL: "https://other.example.test", UpstreamAPIKey: "fixture-replacement",
	})
	require.NoError(t, err)
	fresh, err := store.VerifiedChat(ctx, org, name)
	require.NoError(t, err)
	require.Equal(t, "https://other.example.test", fresh.UpstreamURL)
	decision := check(fresh)
	require.False(t, decision.Allowed)
	require.Contains(t, decision.Violations, "jurisdiction:GLOBAL")
	require.Equal(t, "GLOBAL", fresh.Region)
}
