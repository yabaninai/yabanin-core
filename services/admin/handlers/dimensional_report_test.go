package handlers_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
)

type dimensionalReportRouteStore struct {
	*dimensionsStore
	org   string
	query adminstore.DimensionalReportQuery
	calls int
}

func (s *dimensionalReportRouteStore) QueryDimensionalReport(_ context.Context, org string, q adminstore.DimensionalReportQuery) (adminstore.DimensionalReport, error) {
	s.org, s.query = org, q
	s.calls++
	return adminstore.DimensionalReport{OrgID: org, DimensionalReportQuery: q, TotalGroups: 1,
		Groups: []adminstore.DimensionalReportGroup{{Key: &q.GroupKey, DimensionalReportAmount: adminstore.DimensionalReportAmount{
			Unit: q.Unit, Coverage: dimensions.PrecisionUnknown,
		}}}}, nil
}

const reportRouteQuery = "&meter=energy.grid&unit=Wh&slice=request&group_key=req-missing&pool=node-pool" +
	"&from=2026-12-21T00:00:00.000000001Z&to=2026-12-22T00:00:00Z&page=1&page_size=5"

func TestDimensionalReportMountedScope(t *testing.T) {
	store := &dimensionalReportRouteStore{dimensionsStore: dimsOwnAdminStore()}
	router := dimsRouter(store)
	cookie := makeSessionCookie(t, "member@x.test", false, orgRoutingSecret)
	path := dimBasePath + "/report?org_id="
	for _, tc := range []struct {
		name, query, session string
		status               int
	}{
		{"anonymous", dimOwnOrg + reportRouteQuery, "", http.StatusUnauthorized},
		{"foreign organization", dimForeignOrg + reportRouteQuery, cookie, http.StatusNotFound},
		{"repeated unit", dimOwnOrg + reportRouteQuery + "&unit=kWh", cookie, http.StatusBadRequest},
		{"unit list", dimOwnOrg + "&meter=energy.grid&unit=Wh,kWh&slice=day&from=2026-12-21T00:00:00Z&to=2026-12-22T00:00:00Z", cookie, http.StatusBadRequest},
		{"unknown parameter", dimOwnOrg + reportRouteQuery + "&units=kWh", cookie, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := dimsRequest(t, router, http.MethodGet, path+tc.query, tc.session, "", false)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Zero(t, store.calls)
		})
	}
	w := dimsRequest(t, router, http.MethodGet, path+dimOwnOrg+reportRouteQuery, cookie, "", false)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, 1, store.calls)
	require.Equal(t, dimOwnOrg, store.org)
	require.Equal(t, dimOwnOrg, store.query.TenantID)
	require.Equal(t, 1, store.query.From.Nanosecond())
	require.JSONEq(t, `{
"org_id":"6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11","tenant_id":"6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11",
"meter":"energy.grid","unit":"Wh","slice":"request","group_key":"req-missing","pool":"node-pool",
"from":"2026-12-21T00:00:00.000000001Z","to":"2026-12-22T00:00:00Z","page":1,"page_size":5,
"total_groups":1,"groups":[{"key":"req-missing","quantity":null,"unit":"Wh","coverage":"unknown"}]
}`, w.Body.String())
}

func TestDimensionalReportPermissionParity(t *testing.T) {
	for _, tc := range []struct {
		role   adminstore.OrgRole
		status int
		calls  int
	}{{adminstore.RoleReader, http.StatusOK, 1}, {adminstore.RolePartner, http.StatusNotFound, 0}} {
		t.Run(string(tc.role), func(t *testing.T) {
			store := &dimensionalReportRouteStore{dimensionsStore: newDimensionsStore(map[string]adminstore.OrgRole{dimOwnOrg: tc.role})}
			cookie := makeSessionCookie(t, "member@x.test", false, orgRoutingSecret)
			w := dimsRequest(t, dimsRouter(store), http.MethodGet, dimBasePath+"/report?org_id="+dimOwnOrg+reportRouteQuery, cookie, "", false)
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.calls, store.calls)
		})
	}
}
