//go:build integration

package adminstore

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIntegration_RequestDetailOriginalsRetention(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	orgID, _, _ := corpusOrg(t, store, ctx, "detail-retention")
	key := corpusRequestRow(t, store, ctx, orgID, "detail-retention-request")
	_, err := pool.Exec(ctx, `UPDATE request_logs SET upstream_request=$2::jsonb WHERE id=$1`, key, `{"message":"hello"}`)
	require.NoError(t, err)
	on := true
	require.NoError(t, store.UpdateOrgOriginalRetention(ctx, orgID, &on))
	ctx = WithRequestPayloadAccess(ctx, RequestPayloadAccess{Grant: true, Originals: true})
	d, err := store.GetRequestDetailOriginalsRow(ctx, orgID, key)
	require.NoError(t, err)
	require.JSONEq(t, `{"message":"hello"}`, string(d.UpstreamRequest))
	_, err = store.GetRequestDetailOriginalsRow(ctx, orgID, 9223372036854775807)
	require.ErrorIs(t, err, ErrNotFound)
	require.NotErrorIs(t, err, ErrDetailRetentionUnavailable)
	_, err = store.GetRequestDetailOriginalsRow(ctx, "00000000-0000-0000-0000-000000000000", key)
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, err, ErrDetailRetentionUnavailable)
	on = false
	require.NoError(t, store.UpdateOrgOriginalRetention(ctx, orgID, &on))
	d, err = store.GetRequestDetailOriginalsRow(ctx, orgID, key)
	require.ErrorIs(t, err, ErrOriginalRetentionDisabled)
	require.Nil(t, d)
}
