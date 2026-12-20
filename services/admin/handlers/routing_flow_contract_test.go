package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

const (
	routingFlowOrg     = "11111111-1111-4111-8111-111111111111"
	routingFlowForeign = "22222222-2222-4222-8222-222222222222"
	routingFlowPath    = "/api/routing/flow?from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z&org_id="
)

type routingFlowContractStore struct {
	routingActualStore
	queries  []adminstore.RoutingFlowQuery
	mapReads int
}

func (s *routingFlowContractStore) GetRoutingFlow(_ context.Context, q adminstore.RoutingFlowQuery) (*adminstore.RoutingFlowPage, error) {
	s.queries = append(s.queries, q)
	return &adminstore.RoutingFlowPage{
		RoutingFlowQuery: q, Rows: []adminstore.RoutingFlowRow{},
		Coverage: adminstore.RoutingFlowCoverage{ProviderIdentity: "not_recorded"},
	}, nil
}

func (s *routingFlowContractStore) GetRoutingMap(context.Context, string) (*adminstore.RoutingMap, error) {
	s.mapReads++
	return &adminstore.RoutingMap{Aliases: []adminstore.RoutingMapAlias{{Alias: "unused", TargetModel: "configured"}}}, nil
}

func TestRoutingFlowDoesNotSynthesizeConfiguredEdges(t *testing.T) {
	store := &routingFlowContractStore{}
	router := handlers.New(store, orgRoutingSecret, "localhost", nil).SetupRouter()
	root := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
	w := routingActualGet(t, router, "/api/routing/map?org_id="+routingFlowOrg, root)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "unused")
	w = routingActualGet(t, router, routingFlowPath+routingFlowOrg, root)
	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"rows":[]`)
	assert.NotContains(t, w.Body.String(), "unused")
	assert.Equal(t, 1, store.mapReads)
}

func TestRoutingFlowMountedGrantContract(t *testing.T) {
	store := &routingFlowContractStore{}
	store.roles = map[string]adminstore.OrgRole{
		routingFlowOrg: adminstore.RoleReader, routingFlowForeign: adminstore.RolePartner,
	}
	router := handlers.New(store, orgRoutingSecret, "localhost", nil).SetupRouter()
	root := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
	reader := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	assert.Equal(t, http.StatusUnauthorized, routingActualGet(t, router, routingFlowPath+routingFlowOrg, "").Code)
	assert.Equal(t, http.StatusNotFound, routingActualGet(t, router, routingFlowPath+routingFlowForeign, reader).Code)
	assert.Equal(t, http.StatusNotFound, routingActualGet(t, router, routingFlowPath+"33333333-3333-4333-8333-333333333333", reader).Code)
	assert.Equal(t, http.StatusBadRequest, routingActualGet(t, router, routingFlowPath+routingFlowOrg+"&limit=201", root).Code)
	require.Empty(t, store.queries)

	w := routingActualGet(t, router, routingFlowPath+routingFlowOrg+"&limit=1&offset=2&model_used=recorded", reader)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, `{"org_id":"11111111-1111-4111-8111-111111111111","from":"2026-01-01T00:00:00Z",
		"to":"2026-01-02T00:00:00Z","model_used":"recorded","limit":1,"offset":2,"rows":[],"next_offset":null,
		"coverage":{"terminal_rows":0,"attributed_rows":0,"unattributed_rows":0,"attribution_share":null,
		"client_calls_exact":false,"provider_identity":"not_recorded"}}`, w.Body.String())
	require.Len(t, store.queries, 1)
	assert.Equal(t, routingFlowOrg, store.queries[0].OrgID)
	assert.Equal(t, "recorded", store.queries[0].UsedModel)
	assert.Equal(t, int64(2), store.queries[0].Offset)

	w = routingActualGet(t, router, routingFlowPath+routingFlowForeign, root)
	require.Equal(t, http.StatusOK, w.Code)
	var page adminstore.RoutingFlowPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	assert.Equal(t, routingFlowForeign, page.OrgID)
}
