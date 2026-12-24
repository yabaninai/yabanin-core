package handlers_test

import (
	"net/http"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

func TestDimensionalMeterUnitFilterEchoesEmptyScope(t *testing.T) {
	store, router := dimsQueryRouter()
	w := dimsRequest(t, router, http.MethodGet, dimQueryPath+"&meter=usage.cost&unit=USD", dimsRootCookie(t), "", true)
	dimsExpect(t, w, http.StatusOK, "exact pair")
	require.Len(t, store.queries, 1)
	require.Equal(t, adminstore.DimensionalMeterUnitFilter{Meter: "usage.cost", Unit: "USD"}, store.queries[0].Group)
	got := dimsJSON(t, w)
	dimsExpectField(t, got, "meter", "usage.cost")
	dimsExpectField(t, got, "unit", "USD")
	dimsExpectField(t, got, "total", float64(0))
	require.Empty(t, got["components"])
}

func TestDimensionalMeterUnitFilterRejectsInvalidScope(t *testing.T) {
	for _, tc := range []struct{ name, suffix string }{
		{"missing unit", "&meter=usage.cost"},
		{"missing meter", "&unit=USD"},
		{"empty pair", "&meter=&unit="},
		{"duplicate meter", "&meter=usage.cost&meter=usage.cost&unit=USD"},
		{"duplicate unit", "&meter=usage.cost&unit=USD&unit=EUR"},
		{"padded unit", "&meter=usage.cost&unit=USD%20"},
		{"control byte", "&meter=usage.cost%00&unit=USD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, router := dimsQueryRouter()
			dimsExpectStatus(t, router, http.MethodGet, dimQueryPath+tc.suffix, dimsRootCookie(t), "", true, http.StatusBadRequest, tc.name)
			dimsExpectNoStoreCall(t, store, tc.name)
		})
	}
}
