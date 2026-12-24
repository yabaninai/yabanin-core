package handlers_test

import (
	"net/http"
	"strings"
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
		{"encoded duplicate meter", "&meter=usage.cost&%6deter=usage.cost&unit=USD"},
		{"encoded duplicate unit", "&meter=usage.cost&unit=USD&%75nit=USD"},
		{"129-byte meter", "&meter=" + strings.Repeat("%C3%A9", 64) + "a&unit=USD"},
		{"129-byte unit", "&meter=usage.cost&unit=" + strings.Repeat("%C3%A9", 64) + "a"},
		{"invalid UTF-8 meter", "&meter=usage%FF&unit=USD"},
		{"invalid UTF-8 unit", "&meter=usage.cost&unit=%C3"},
		{"control byte", "&meter=usage.cost%00&unit=USD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, router := dimsQueryRouter()
			dimsExpectStatus(t, router, http.MethodGet, dimQueryPath+tc.suffix, dimsRootCookie(t), "", true, http.StatusBadRequest, tc.name)
			dimsExpectNoStoreCall(t, store, tc.name)
		})
	}
}

func TestDimensionalMeterUnitFilterPreservesDecodedValues(t *testing.T) {
	for _, tc := range []struct{ name, suffix, meter, unit string }{
		{"128-byte pair", "&meter=" + strings.Repeat("%C3%A9", 64) + "&unit=" + strings.Repeat("x", 128), strings.Repeat("é", 64), strings.Repeat("x", 128)},
		{"escaped delimiters", "&meter=usage%26tax&unit=USD%2Fh", "usage&tax", "USD/h"},
		{"literal plus and interior space", "&meter=energy%2Bheat&unit=kW+h", "energy+heat", "kW h"},
		{"legacy surrounding whitespace", "&meter=%20usage.cost&unit=USD%20", " usage.cost", "USD "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, router := dimsQueryRouter()
			w := dimsRequest(t, router, http.MethodGet, dimQueryPath+tc.suffix, dimsRootCookie(t), "", true)
			dimsExpect(t, w, http.StatusOK, tc.name)
			require.Len(t, store.queries, 1)
			require.Equal(t, adminstore.DimensionalMeterUnitFilter{Meter: tc.meter, Unit: tc.unit}, store.queries[0].Group)
			got := dimsJSON(t, w)
			dimsExpectField(t, got, "meter", tc.meter)
			dimsExpectField(t, got, "unit", tc.unit)
		})
	}
}
