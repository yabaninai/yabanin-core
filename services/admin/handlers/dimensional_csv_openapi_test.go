package handlers

import (
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"gopkg.in/yaml.v3"
)

type csvResponseProperty struct {
	Type    string `yaml:"type"`
	Minimum int    `yaml:"minimum"`
	Maximum int    `yaml:"maximum"`
}

type csvResponseSchema struct {
	Type       string                         `yaml:"type"`
	Required   []string                       `yaml:"required"`
	Properties map[string]csvResponseProperty `yaml:"properties"`
}

type csvResponse struct {
	Description string `yaml:"description"`
	Content     map[string]struct {
		Schema csvResponseSchema `yaml:"schema"`
	} `yaml:"content"`
}

type dimensionalCSVOpenAPIOperation struct {
	Summary    string `yaml:"summary"`
	Operation  string `yaml:"operationId"`
	Permission string `yaml:"x-permission"`
	Parameters []struct {
		Name        string `yaml:"name"`
		In          string `yaml:"in"`
		Required    bool   `yaml:"required"`
		Description string `yaml:"description"`
	} `yaml:"parameters"`
	RequestBody struct {
		Required bool `yaml:"required"`
		Content  map[string]struct {
			Schema struct {
				Type        string `yaml:"type"`
				Description string `yaml:"description"`
			} `yaml:"schema"`
		} `yaml:"content"`
	} `yaml:"requestBody"`
	Responses map[string]csvResponse `yaml:"responses"`
}

func TestDimensionalCSVOpenAPIContract(t *testing.T) {
	specBytes, err := os.ReadFile(adminOpenAPISpec)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]dimensionalCSVOpenAPIOperation `yaml:"paths"`
	}
	if err := yaml.Unmarshal(specBytes, &spec); err != nil {
		t.Fatalf("parse admin OpenAPI spec: %v", err)
	}
	operation, ok := spec.Paths["/api/admin/dimensions/import/csv"]["post"]
	if !ok {
		t.Fatal("POST /api/admin/dimensions/import/csv is missing from admin OpenAPI")
	}
	assertCSVRequestScope(t, operation)
	assertCSVRequestBody(t, operation)
	assertCSVWireResponses(t, operation.Responses)
}

func assertCSVRequestScope(t *testing.T, operation dimensionalCSVOpenAPIOperation) {
	t.Helper()
	if operation.Operation != "importDimensionalObservationsCSV" || operation.Permission != "session" {
		t.Errorf("operation identity/auth = (%q, %q), want importDimensionalObservationsCSV/session", operation.Operation, operation.Permission)
	}
	if !strings.Contains(operation.Summary, "budgets.manage member or root") {
		t.Errorf("summary does not identify budgets.manage member or root: %q", operation.Summary)
	}
	org := assertDimensionalCSVOpenAPIParameter(t, operation.Parameters, "org_id", true)
	if org != nil && !strings.Contains(org.Description, "exactly once") {
		t.Errorf("org_id must document its single-value requirement: %q", org.Description)
	}
	tenant := assertDimensionalCSVOpenAPIParameter(t, operation.Parameters, "tenant_id", false)
	if tenant != nil && !strings.Contains(tenant.Description, "Optional tenant label") {
		t.Errorf("tenant_id is not documented as an optional tenant label: %q", tenant.Description)
	}
}

func assertCSVRequestBody(t *testing.T, operation dimensionalCSVOpenAPIOperation) {
	t.Helper()
	if !operation.RequestBody.Required {
		t.Error("CSV request body is not required")
	}
	csvBody, ok := operation.RequestBody.Content["text/csv"]
	if !ok || csvBody.Schema.Type != "string" {
		t.Fatalf("request body content = %#v, want text/csv string", operation.RequestBody.Content)
	}
	for _, contract := range []string{
		"at most 1 MiB",
		"external_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle",
		"At most 1000 data rows",
	} {
		if !strings.Contains(csvBody.Schema.Description, contract) {
			t.Errorf("CSV schema description lacks %q", contract)
		}
	}
}

func assertDimensionalCSVOpenAPIParameter(t *testing.T, parameters []struct {
	Name        string `yaml:"name"`
	In          string `yaml:"in"`
	Required    bool   `yaml:"required"`
	Description string `yaml:"description"`
}, name string, required bool) *struct {
	Name        string `yaml:"name"`
	In          string `yaml:"in"`
	Required    bool   `yaml:"required"`
	Description string `yaml:"description"`
} {
	t.Helper()
	for i := range parameters {
		parameter := &parameters[i]
		if parameter.Name == name {
			if parameter.In != "query" || parameter.Required != required {
				t.Errorf("%s parameter = in:%q required:%t, want query required:%t", name, parameter.In, parameter.Required, required)
			}
			return parameter
		}
	}
	t.Errorf("%s query parameter is missing", name)
	return nil
}

func assertCSVWireResponses(t *testing.T, responses map[string]csvResponse) {
	t.Helper()
	if _, ok := responses["413"]; ok {
		t.Error("CSV wire-size refusal is 400, not 413")
	}
	assertDimensionalCSVOpenAPIResponse(t, responses, "200", "atomically", "imported")
	assertDimensionalCSVOpenAPIResponse(t, responses, "400", "input over 1 MiB", "bounded data-row number", "no batch rows are stored")
	assertDimensionalCSVOpenAPIResponse(t, responses, "409", "within the upload", "stored CSV identity", "unit mismatch returns 400", "bounded data-row number", "no batch rows are stored")
	// The lost-acknowledgement instruction must name the read that settles it.
	assertDimensionalCSVOpenAPIResponse(t, responses, "500", "not disclosed", "outcome is unknown", "partial batch is never committed", "before retrying",
		"GET /api/admin/dimensions/components", "csv_external_id")
	bounded := csvResponseProperty{Type: "integer", Minimum: 1, Maximum: 1000}
	message := csvResponseProperty{Type: "string"}
	for status, want := range map[string]csvResponseSchema{
		"200": {"object", []string{"imported"}, map[string]csvResponseProperty{"imported": bounded}},
		"400": {"object", []string{"error"}, map[string]csvResponseProperty{"error": message, "row": bounded}},
		"409": {"object", []string{"error", "row"}, map[string]csvResponseProperty{"error": message, "row": bounded}},
	} {
		got := responses[status].Content["application/json"].Schema
		slices.Sort(got.Required)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s JSON schema = %+v, want %+v", status, got, want)
		}
	}
}

func TestDimensionalCSVImportWireBoundaries(t *testing.T) {
	const org = "550e8400-e29b-41d4-a716-446655440000"
	// Blank lines do not change the records, so only the byte count distinguishes the two requests.
	atLimit := dimensionalCSVHTTPFixture + strings.Repeat("\n", (1<<20)-len(dimensionalCSVHTTPFixture))
	lines := strings.Split(dimensionalCSVHTTPFixture, "\n")
	for _, tc := range []struct {
		name, body string
		status     int
		reply      string
		storeCalls int
	}{
		{"at limit", atLimit, 200, `{"imported":2}`, 1},
		{"one byte over", atLimit + "\n", 400, `{"error":"invalid dimensional CSV batch"}`, 0},
		{"duplicate in upload", strings.Join([]string{lines[0], lines[1], lines[1], ""}, "\n"), 409, `{"error":"CSV identity collision","row":2}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &dimensionalCSVHTTPStore{}
			req := dimensionalCSVHTTPRequest(t.Context(), org, tc.body)
			req = req.WithContext(WithOrgRole(req.Context(), org, adminstore.RoleOrgAdmin))
			w := httptest.NewRecorder()
			New(store, "session", "", nil).DimensionalCSVImport()(w, req)
			if w.Code != tc.status || strings.TrimSpace(w.Body.String()) != tc.reply || store.calls != tc.storeCalls {
				t.Fatalf("got %d %q and %d store calls; want %d %s and %d store calls", w.Code, w.Body.String(), store.calls, tc.status, tc.reply, tc.storeCalls)
			}
		})
	}
}

func assertDimensionalCSVOpenAPIResponse(t *testing.T, responses map[string]csvResponse, status string, details ...string) {
	t.Helper()
	response, ok := responses[status]
	if !ok {
		t.Errorf("response %s is missing", status)
		return
	}
	for _, detail := range details {
		if !strings.Contains(response.Description, detail) {
			t.Errorf("response %s description %q lacks %q", status, response.Description, detail)
		}
	}
}
