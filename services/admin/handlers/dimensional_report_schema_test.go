package handlers

import (
	"encoding/json"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"
)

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
