package handlers

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

var mountedDimensionalReportFrom = time.Date(2026, 12, 21, 0, 0, 0, 1, time.UTC)

func mountedDimensionalReportComponents(t *testing.T, overflow bool) []dimensions.Component {
	t.Helper()
	type observation struct {
		event, request, quantity, source string
		boundary                         dimensions.Boundary
	}
	rows := []observation{
		{"node", "node", "0.300000000000000001", "pool", dimensions.BoundaryMeasurement},
		{"req-a", "req-a", "0.1", "pool", dimensions.BoundaryAllocation},
		{"req-b", "req-b", "0.2", "pool", dimensions.BoundaryAllocation},
		{"unrelated", "unrelated", "0.02", "direct", dimensions.BoundaryMeasurement},
	}
	if overflow {
		rows[3].quantity = "99999999999999999999999999999999999999"
		rows = append(rows, observation{"overflow", "unrelated", "1", "direct", dimensions.BoundaryMeasurement})
	}
	components := make([]dimensions.Component, 0, len(rows))
	for _, row := range rows {
		quantity, err := dimensions.ParseDecimal(row.quantity)
		require.NoError(t, err)
		components = append(components, dimensions.Component{
			TenantID: "logical-tenant", EventID: row.event, ComponentID: row.event, RequestID: row.request,
			Meter: "energy.grid", Unit: "Wh", Quantity: &quantity, SourceKind: "test", SourceRef: row.source,
			Method: "direct", FactorVersion: "fixture-v1", EventTime: mountedDimensionalReportFrom, EffectiveTime: mountedDimensionalReportFrom,
			Boundary: row.boundary, Precision: dimensions.PrecisionExact, Lifecycle: dimensions.LifecycleFinal,
		})
	}
	return components
}

func TestDimensionalReportMountedFixtureComponentsValidate(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		for _, component := range mountedDimensionalReportComponents(t, overflow) {
			require.NoError(t, component.Validate(), "fixture %s", component.EventID)
		}
	}
}

func reportOpenAPISchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc := loadSpecDocument(t, adminOpenAPISpec)
	path := specChildNode(specChildNode(doc, "paths"), "/api/admin/dimensions/report")
	responses := specChildNode(specChildNode(path, "get"), "responses")
	content := specChildNode(specChildNode(responses, "200"), "content")
	node := specChildNode(specChildNode(content, "application/json"), "schema")
	require.NotNil(t, node)
	var data map[string]any
	require.NoError(t, node.Decode(&data))
	normalizeReportNullability(data)
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	const resource = "urn:yabanin:dimensional-report"
	require.NoError(t, compiler.AddResource(resource, data))
	schema, err := compiler.Compile(resource)
	require.NoError(t, err)
	return schema
}

func normalizeReportNullability(value any) {
	switch v := value.(type) {
	case map[string]any:
		if v["nullable"] == true {
			v["type"] = []any{v["type"], "null"}
			delete(v, "nullable")
		}
		for _, item := range v {
			normalizeReportNullability(item)
		}
	case []any:
		for _, item := range v {
			normalizeReportNullability(item)
		}
	}
}

func TestDimensionalReportOpenAPINestedSchema(t *testing.T) {
	schema := reportOpenAPISchema(t)
	fixture := `{"org_id":"org","tenant_id":"tenant","meter":"m","unit":"Wh","slice":"meter",
"from":"2026-12-21T00:00:00Z","to":"2026-12-22T00:00:00Z","page":1,"page_size":1,"total_groups":1,
"groups":[{"key":null,"unit":"Wh","quantity":null,"coverage":"unknown"}],
"allocation":{"total":{"unit":"Wh","quantity":"1","coverage":"exact"},
"shares":[{"key":"r","unit":"Wh","quantity":"1","coverage":"exact"}],
"unallocated":{"unit":"Wh","quantity":"0","coverage":"exact"}}}`
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(fixture), &body))
	require.NoError(t, schema.Validate(body))
	allocation, ok := body["allocation"].(map[string]any)
	require.True(t, ok)
	allocation["shares"] = []any{map[string]any{"key": "r", "unit": "Wh", "quantity": 1, "coverage": "exact"}}
	require.Error(t, schema.Validate(body))
}
