package handlers

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
)

// Inside a YAML flow mapping a plain scalar ends at its first comma. An
// unquoted description is therefore cut short and its remainder becomes a
// keyless entry, so the dimensional contract text is checked as parsed.

func TestDimensionalRoutes_OpenAPITextParsesIntact(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	dimensional := map[string]bool{}
	for _, route := range inventoryRoutes(t) {
		if route.Pattern == "/api/admin/meters" || strings.HasPrefix(route.Pattern, "/api/admin/dimensions/") {
			dimensional[route.Method+" "+route.Pattern] = true
		}
	}
	if len(dimensional) == 0 {
		t.Fatal("the router serves no dimensional route, so the guard would be vacuous")
	}
	seen := 0
	walkOperations(t, doc, adminOpenAPISpec, func(key string, opNode *yaml.Node, _ deprecationMeta) {
		if dimensional[key] {
			seen++
			expectOperationTextIntact(t, key, opNode)
		}
	})
	if seen != len(dimensional) {
		t.Errorf("documented dimensional operations = %d, want the %d the router serves", seen, len(dimensional))
	}
	expectDimensionalSchemasIntact(t, doc)
}

// expectOperationTextIntact checks every parameter and response object of
// one dimensional operation as the parser read it.
func expectOperationTextIntact(t *testing.T, key string, opNode *yaml.Node) {
	t.Helper()
	if params := specChildNode(opNode, "parameters"); params != nil {
		for _, p := range params.Content {
			expectSpecObject(t, key+" parameter", p, map[string]bool{
				"name": true, "in": true, "required": true, "schema": true, "description": true})
		}
	}
	if responses := specChildNode(opNode, "responses"); responses != nil {
		for i := 0; i+1 < len(responses.Content); i += 2 {
			status := responses.Content[i].Value
			expectSpecObject(t, key+" "+status, responses.Content[i+1], dimensionalResponseKeys(key, status))
		}
	}
}

func dimensionalResponseKeys(operation, status string) map[string]bool {
	allowed := map[string]bool{"description": true}
	switch operation {
	case "POST /api/admin/dimensions/import/csv":
		allowed["content"] = status == "200" || status == "400" || status == "409"
	case "GET /api/admin/dimensions/report":
		allowed["content"] = status == "200"
	case "GET /api/admin/dimensions/report-presets":
		allowed["content"] = status == "200"
	}
	return allowed
}

// expectDimensionalSchemasIntact checks every property object of the three
// dimensional schemas and holds each property map to the members the typed
// decoder binds: a missing schema or properties node, an empty or an
// incomplete map and an undocumented property all fail.
func expectDimensionalSchemasIntact(t *testing.T, doc *yaml.Node) {
	t.Helper()
	propertyKeys := map[string]bool{
		"type": true, "description": true, "minimum": true, "maxLength": true, "readOnly": true,
		"enum": true, "format": true, "items": true, "required": true, "properties": true, "nullable": true,
		"minItems": true, "maxItems": true, "additionalProperties": true,
	}
	schemas := specChildNode(specChildNode(doc, "components"), "schemas")
	for name, schema := range map[string]*jsonSchema{
		"DimensionalMeter":        jsonSchemaOf(adminstore.DimensionalMeter{}),
		"DimensionalObservations": jsonSchemaOf(dimensionalObservationsBody{}),
		"DimensionalComponent":    jsonSchemaOf(dimensions.Component{}),
	} {
		expectSchemaProperties(t, name, specChildNode(schemas, name), schema, propertyKeys)
	}
}

// TestDimensionalComponents_DocumentedFiltersMatchTheRead: the query
// parameters the contract documents for the scoped read are exactly the
// ones the handler binds, so the CSV reconciliation filter can be neither
// read without being documented nor documented without being read, and its
// stated rule is the rule the handler refuses by.
func TestDimensionalComponents_DocumentedFiltersMatchTheRead(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	read := specChildNode(specChildNode(specChildNode(doc, "paths"), "/api/admin/dimensions/components"), "get")
	var documented []string
	descriptions := map[string]string{}
	for _, parameter := range specChildNode(read, "parameters").Content {
		name := specChildNode(parameter, "name").Value
		documented = append(documented, name)
		if described := specChildNode(parameter, "description"); described != nil {
			descriptions[name] = described.Value
		}
	}
	slices.Sort(documented)
	if want := []string{"csv_external_id", "from", "meter", "org_id", "page", "page_size", "request_id", "tenant_id", "to", "unit"}; !slices.Equal(documented, want) {
		t.Errorf("documented query parameters = %v, want exactly the ones the handler binds %v", documented, want)
	}
	for _, contract := range []string{"appear once", "non-empty", "identifier", "echoed", "reconciled"} {
		if !strings.Contains(descriptions["csv_external_id"], contract) {
			t.Errorf("csv_external_id description lacks the handler's rule %q: %q", contract, descriptions["csv_external_id"])
		}
	}
	assertDocumentedMeterUnitPair(t, descriptions)
	responses := specChildNode(read, "responses")
	for i := 0; i+1 < len(responses.Content); i += 2 {
		status, response := responses.Content[i].Value, responses.Content[i+1]
		if (status == "200" || status == "400") && !strings.Contains(specChildNode(response, "description").Value, "csv_external_id") {
			t.Errorf("the %s description must state how csv_external_id is answered or refused", status)
		}
	}
}

func assertDocumentedMeterUnitPair(t *testing.T, descriptions map[string]string) {
	t.Helper()
	for _, name := range []string{"meter", "unit"} {
		for _, rule := range []string{"Exact, case-sensitive match to the stored " + name, "Give both meter and unit once or omit both"} {
			if !strings.Contains(descriptions[name], rule) {
				t.Errorf("%s description lacks rule %q: %q", name, rule, descriptions[name])
			}
		}
	}
}

func TestDimensionalRoutes_DecimalNullContract(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	schemas := specChildNode(specChildNode(doc, "components"), "schemas")
	component := specChildNode(schemas, "DimensionalComponent")
	properties := specChildNode(component, "properties")
	for where, property := range map[string]*yaml.Node{
		"quantity": specChildNode(properties, "quantity"),
		"bounds":   specChildNode(properties, "bounds"),
	} {
		nullable := specChildNode(property, "nullable")
		if nullable == nil || nullable.Value != "true" {
			t.Errorf("DimensionalComponent.%s must document nullable wire semantics", where)
		}
	}
}

func TestDimensionalRoutes_BoundsEndpointsAreRequiredNonNullableStrings(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	schemas := specChildNode(specChildNode(doc, "components"), "schemas")
	component := specChildNode(schemas, "DimensionalComponent")
	bounds := specChildNode(specChildNode(component, "properties"), "bounds")
	required := specChildNode(bounds, "required")
	if !yamlSequenceContains(required, "lower") || !yamlSequenceContains(required, "upper") {
		t.Errorf("bounds.lower and bounds.upper must both be required")
	}
	properties := specChildNode(bounds, "properties")
	for _, name := range []string{"lower", "upper"} {
		property := specChildNode(properties, name)
		typeNode := specChildNode(property, "type")
		if typeNode == nil || typeNode.Value != "string" {
			t.Errorf("bounds.%s must be a string, got %v", name, typeNode)
		}
		nullable := specChildNode(property, "nullable")
		if nullable != nil && (nullable.Tag != "!!bool" || nullable.Value != "false") {
			t.Errorf("bounds.%s must be non-null, got nullable %v", name, nullable)
		}
	}
}

func yamlSequenceContains(node *yaml.Node, value string) bool {
	if node == nil || node.Kind != yaml.SequenceNode {
		return false
	}
	for _, item := range node.Content {
		if item.Value == value {
			return true
		}
	}
	return false
}

// expectSchemaProperties requires the documented property map of one schema
// to equal its members exactly, then checks every property object and, for
// a nested object such as bounds, its own property map.
func expectSchemaProperties(t *testing.T, where string, schema *yaml.Node, want *jsonSchema, propertyKeys map[string]bool) {
	t.Helper()
	props := specChildNode(schema, "properties")
	if schema == nil {
		t.Errorf("schema %s is missing from components.schemas", where)
		return
	}
	expectClosedObject(t, where, schema)
	if props == nil || props.Kind != yaml.MappingNode || len(props.Content) == 0 {
		t.Errorf("schema %s has no properties, so its members would go unchecked", where)
		return
	}
	documented := map[string]bool{}
	for i := 0; i+1 < len(props.Content); i += 2 {
		name, node := props.Content[i].Value, props.Content[i+1]
		documented[name] = true
		member := want.members[name]
		if member == nil {
			t.Errorf("%s.%s is not a member of the request type: document only what the API binds", where, name)
		}
		expectSpecObject(t, where+"."+name, node, propertyKeys)
		if member != nil && len(member.members) > 0 {
			expectSchemaProperties(t, where+"."+name, node, member, propertyKeys)
		}
	}
	expectEveryMember(t, where, want, documented)
}

// The strict walk refuses a key that is not an exact member at the top
// level of both POST bodies and inside the nested component and its
// bounds, so each of these request objects must be closed in the contract
// rather than leave an unknown key unsaid.
func TestDimensionalRoutes_RequestSchemasRefuseAnUnknownKey(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	schemas := specChildNode(specChildNode(doc, "components"), "schemas")
	component := specChildNode(schemas, "DimensionalComponent")
	bounds := specChildNode(specChildNode(component, "properties"), "bounds")
	for name, schema := range map[string]*yaml.Node{
		"DimensionalMeter":                       specChildNode(schemas, "DimensionalMeter"),
		"DimensionalObservations":                specChildNode(schemas, "DimensionalObservations"),
		"DimensionalComponent":                   component,
		"DimensionalComponent.properties.bounds": bounds,
	} {
		expectClosedObject(t, name, schema)
	}
}

// Both capped arrays of a delivery state in the contract the number the
// strict walk refuses at.
func TestDimensionalRoutes_CappedArraysStateTheirCap(t *testing.T) {
	doc := loadSpecDocument(t, adminOpenAPISpec)
	schemas := specChildNode(specChildNode(doc, "components"), "schemas")
	observations := specChildNode(specChildNode(schemas, "DimensionalObservations"), "properties")
	component := specChildNode(specChildNode(schemas, "DimensionalComponent"), "properties")
	for where, property := range map[string]*yaml.Node{
		"DimensionalObservations.components":   specChildNode(observations, "components"),
		"DimensionalComponent.coverage_meters": specChildNode(component, "coverage_meters"),
	} {
		if got := specChildNode(property, "maxItems"); got == nil || got.Value != "1000" {
			t.Errorf("schema %s must declare maxItems: 1000, got %v", where, got)
		}
	}
}

// expectClosedObject requires additionalProperties: false on one object of
// a request body, because the strict walk answers 400 to a key that is no
// member.
func expectClosedObject(t *testing.T, where string, schema *yaml.Node) {
	t.Helper()
	closed := specChildNode(schema, "additionalProperties")
	if closed == nil || closed.Tag != "!!bool" || closed.Value != "false" {
		t.Errorf("schema %s must declare additionalProperties: false, because the request body refuses a key that is not a member", where)
	}
}

// expectEveryMember fails for each member of the request type the
// property map leaves out.
func expectEveryMember(t *testing.T, where string, want *jsonSchema, documented map[string]bool) {
	t.Helper()
	for name := range want.members {
		if !documented[name] {
			t.Errorf("schema %s does not document member %q", where, name)
		}
	}
}

// isSpecImplicitEmpty reports whether node is the empty value a mapping entry
// gets when nothing follows its key: what a comma leaves behind inside an
// unquoted flow-mapping scalar.
func isSpecImplicitEmpty(node *yaml.Node) bool {
	return node.Kind == yaml.ScalarNode && node.Tag == "!!null" && node.Value == ""
}

// expectSpecObject reports every keyless entry of one spec object and every
// key outside the documented set, and requires a non-empty string
// description.
func expectSpecObject(t *testing.T, where string, node *yaml.Node, allowed map[string]bool) {
	t.Helper()
	if node.Kind != yaml.MappingNode {
		t.Errorf("%s: want a mapping node, got kind %d", where, node.Kind)
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch {
		case isSpecImplicitEmpty(value):
			t.Errorf("%s: keyless entry %q: quote the description so a comma cannot split it", where, key.Value)
		case !allowed[key.Value]:
			t.Errorf("%s: unexpected key %q: extend the documented key set or keep the object to it", where, key.Value)
		}
		if key.Value == "description" && (value.Tag != "!!str" || value.Value == "") {
			t.Errorf("%s: description must be a non-empty string, got %q", where, value.Value)
		}
	}
}

// specChildNode returns the value node stored under key in a YAML mapping, or nil.
func specChildNode(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
