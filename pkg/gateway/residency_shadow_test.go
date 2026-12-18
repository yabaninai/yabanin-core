package cli

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/shadow"
	"github.com/stretchr/testify/require"
)

func TestConfigureShadowDispatcherResidencyLookup(t *testing.T) {
	gwGapRestoreShadow(t)
	log := testLogger()
	closedPool, err := pgxpool.New(t.Context(), "postgres://fixture@127.0.0.1/fixture?sslmode=disable&pool_min_conns=0")
	require.NoError(t, err)
	closedPool.Close()
	closedStore := adminstore.New(closedPool, log, nil)

	const pinnedOrg = "00000000-0000-4000-8000-000000000001"
	const globalOrg = "00000000-0000-4000-8000-000000000002"
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		if !strings.Contains(sql, "SELECT residency_region FROM organizations") {
			return gwGapReply{}
		}
		switch {
		case strings.Contains(sql, "'"+pinnedOrg+"'"):
			return gwGapReply{[]uint32{pgtype.TextOID}, [][]string{{"sg"}}, "SELECT 1"}
		case strings.Contains(sql, "'"+globalOrg+"'"):
			return gwGapReply{[]uint32{pgtype.TextOID}, [][]string{{"global"}}, "SELECT 1"}
		default:
			return gwGapReply{}
		}
	})
	store := adminstore.New(pool, log, nil)
	registry := requireResidencyPackLoad(t, "", "")

	for _, tc := range []struct {
		name       string
		store      *adminstore.Store
		registry   *policy.Registry
		orgID      string
		region     string
		wantMirror bool
		wantReason string
	}{
		{"lookup_error_with_packs", closedStore, registry, pinnedOrg, "", false, shadow.SkipResidency},
		{"lookup_error_without_registry", closedStore, nil, pinnedOrg, "", false, shadow.SkipResidency},
		{"pinned_org", store, registry, pinnedOrg, "sg", false, shadow.SkipResidency},
		{"global_org", store, registry, globalOrg, "global", true, shadow.SkipNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			region, err := tc.store.GetOrgResidencyRegion(t.Context(), tc.orgID)
			if tc.region == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.region, region)
			}

			w := &gatewayWiring{l: log, adminStore: tc.store, residency: tc.registry}
			w.cfg.Shadow.Enabled, w.cfg.Shadow.SampleRate, w.cfg.Shadow.Model = true, 1, "candidate"
			var gw gateway
			configureShadowDispatcher(w, &gw)
			require.NotNil(t, gw.shadow)
			mirror, reason := gw.shadow.ShouldMirror(t.Context(), "primary", tc.orgID)
			require.Equal(t, tc.wantMirror, mirror)
			require.Equal(t, tc.wantReason, reason)
		})
	}
}
