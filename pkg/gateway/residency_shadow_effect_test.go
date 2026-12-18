package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/adminstore"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/shadow"
	"github.com/stretchr/testify/require"
)

func shadowRegionStore(t *testing.T, pinnedOrg, globalOrg string) *adminstore.Store {
	t.Helper()
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		if !strings.Contains(sql, "SELECT residency_region FROM organizations") {
			return gwGapReply{}
		}
		switch {
		case strings.Contains(sql, "'"+pinnedOrg+"'"):
			return gwGapReply{[]uint32{pgtype.TextOID}, [][]string{{"SG"}}, "SELECT 1"}
		case strings.Contains(sql, "'"+globalOrg+"'"):
			return gwGapReply{[]uint32{pgtype.TextOID}, [][]string{{"global"}}, "SELECT 1"}
		default:
			return gwGapReply{}
		}
	})
	return adminstore.New(pool, testLogger(), nil)
}

func TestResidencyShadowLookupFailureEffect(t *testing.T) {
	gwGapRestoreShadow(t)
	const pinnedOrg = "00000000-0000-4000-8000-000000000001"
	const globalOrg = "00000000-0000-4000-8000-000000000002"
	log := testLogger()
	store := shadowRegionStore(t, pinnedOrg, globalOrg)
	w := &gatewayWiring{l: log, adminStore: store, residency: registerResidency(residencyDefaults())}
	primary := w.residencyEnforcer().Enforce(t.Context(), pinnedOrg, "primary", "SG", "openai")
	require.True(t, primary.Allowed)
	require.Equal(t, "sg_pdpa_mas", primary.PackID)

	closedPool, err := pgxpool.New(t.Context(), "postgres://fixture@127.0.0.1/fixture?sslmode=disable&pool_min_conns=0")
	require.NoError(t, err)
	closedPool.Close()
	closedStore := adminstore.New(closedPool, log, nil)
	_, err = closedStore.GetOrgResidencyRegion(t.Context(), pinnedOrg)
	require.Error(t, err)

	var calls atomic.Int32
	hit := shadowHitChan()
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		signalShadowHit(hit)
		_, _ = w.Write(completeResp("gpt-4o"))
	}))
	t.Cleanup(sink.Close)
	gw := shadowTestGateway(t, sink.URL, sink.URL)
	w.adminStore, w.cfg = closedStore, gw.cfg
	configureShadowDispatcher(w, gw)
	require.NotNil(t, gw.shadow)
	before := testutil.ToFloat64(shadow.SkippedTotal.WithLabelValues(shadow.SkipResidency))
	gw.fireShadow(t.Context(), nonStreamBody("primary", "hello"), "primary", pinnedOrg, "", "", "pinned-request")
	require.Equal(t, before+1, testutil.ToFloat64(shadow.SkippedTotal.WithLabelValues(shadow.SkipResidency)))
	require.Zero(t, calls.Load())

	completed := make(chan struct{}, 1)
	restore := observeEvent(func(event *eventpub.Event) {
		if event != nil && event.EventType == "request.shadow_completed" && event.RequestID == "global-request" {
			completed <- struct{}{}
		}
	})
	t.Cleanup(restore)
	w.adminStore = store
	configureShadowDispatcher(w, gw)
	gw.fireShadow(t.Context(), nonStreamBody("primary", "hello"), "primary", globalOrg, "", "", "global-request")
	waitShadowCall(t, hit, 2*time.Second)
	select {
	case <-completed:
	case <-time.After(2 * time.Second):
		t.Fatal("shadow completion not observed")
	}
	require.EqualValues(t, 1, calls.Load())
}

func TestResidencyShadowMissingStore(t *testing.T) {
	gwGapRestoreShadow(t)
	gw := shadowTestGateway(t, "http://127.0.0.1:1", "http://127.0.0.1:1")
	w := &gatewayWiring{l: testLogger(), residency: registerResidency(residencyDefaults()), cfg: gw.cfg}
	configureShadowDispatcher(w, gw)
	require.NotNil(t, gw.shadow)
	mirror, reason := gw.shadow.ShouldMirror(t.Context(), "primary", "org")
	require.False(t, mirror)
	require.Equal(t, shadow.SkipResidency, reason)
}
