package handlers

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
)

func TestCheckStrictJSON_AcceptsOneWellFormedObject(t *testing.T) {
	for _, body := range []string{
		`{}`,
		"  {\"a\" : 1, \"b\": [true, null, -1.5e3], \"c\": {\"d\": \"x\"}}\t\n",
		`{"a":"é 😀 \uFFFD \ud83d\ude00","b":"\\ud800","c":"quote \" and slash \/"}`,
		`{"\u0061":1}`,
		`{"a":"uppercase pair \uD83D\uDE00 then lowercase pair \ud83d\ude00"}`,
	} {
		if err := checkStrictJSON([]byte(body), nil); err != nil {
			t.Errorf("checkStrictJSON(%s) = %v, want nil", body, err)
		}
	}
}

func TestCheckStrictJSON_ReportsWhatALenientDecodeWouldRepair(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"an empty body", ``, "exactly one JSON object"},
		{"whitespace only", " \t\n", "exactly one JSON object"},
		{"an array at the top", `[{"a":1}]`, "exactly one JSON object"},
		{"null at the top", `null`, "exactly one JSON object"},
		{"a truncated object", `{"a":`, "malformed JSON body"},
		{"a second document", `{"a":1}{"b":2}`, "exactly one JSON object"},
		{"text after the object", `{"a":1} x`, "exactly one JSON object"},
		{"a NUL byte after the object", "{\"a\":1}\x00", "exactly one JSON object"},
		{"invalid UTF-8", "{\"a\":\"\xff\"}", "valid UTF-8"},
		{"a lone high surrogate", `{"a":"\ud800"}`, "lone surrogate escape"},
		{"a lone low surrogate", `{"a":"x\udc00"}`, "lone surrogate escape"},
		{"a high surrogate before an ordinary escape", `{"a":"\ud800\n"}`, "lone surrogate escape"},
		{"a high surrogate before a high surrogate", `{"a":"\ud800\ud801"}`, "lone surrogate escape"},
		{"a lone surrogate in a key", `{"a\udc00":1}`, "lone surrogate escape"},
		{"a repeated key", `{"a":1,"a":2}`, `duplicate JSON key "a"`},
		{"a repeated nested key", `{"a":{"b":1,"b":2}}`, `duplicate JSON key "b"`},
		{"a repeated key inside an array", `{"a":[{"b":1,"b":2}]}`, `duplicate JSON key "b"`},
		{"a repeated key under an escaped spelling", `{"a":1,"\u0061":2}`, `duplicate JSON key "a"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStrictJSON([]byte(tc.body), nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("checkStrictJSON(%q) = %v, want %q", tc.body, err, tc.want)
			}
		})
	}
}

func TestJSONSchemaOf_NamesTheFieldsTheTypedDecoderBinds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema *jsonSchema
		want   []string
	}{
		{"meter", jsonSchemaOf(adminstore.DimensionalMeter{}),
			[]string{"boundary", "description", "meter", "source_kind", "source_ref", "unit", "version"}},
		{"observations", jsonSchemaOf(dimensionalObservationsBody{}), []string{"components", "tenant_id"}},
	} {
		var got []string
		for name := range tc.schema.members {
			got = append(got, name)
		}
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s schema members = %v, want %v", tc.name, got, tc.want)
		}
	}
	components := dimensionalObservationsSchema.members["components"]
	if components == nil || components.elem == nil || components.maxItems != maxDimensionalObservations {
		t.Fatalf("components must be a capped array of components, got %+v", components)
	}
	for _, instant := range []string{"event_time", "effective_time"} {
		if member := components.elem.members[instant]; member == nil || !member.instant {
			t.Errorf("%s must be an instant, got %+v", instant, member)
		}
	}
}

func TestJSONSchemaOf_DecimalAndBoundsUseStringWireType(t *testing.T) {
	component := jsonSchemaOf(dimensions.Component{})
	quantity := component.members["quantity"]
	if quantity == nil || quantity.kind != reflect.String {
		t.Fatalf("quantity wire value must be a JSON string, got %+v", quantity)
	}
	bounds := component.members["bounds"]
	if bounds == nil || bounds.kind != reflect.Struct {
		t.Fatalf("bounds must remain an object, got %+v", bounds)
	}
	for _, name := range []string{"lower", "upper"} {
		bound := bounds.members[name]
		if bound == nil || bound.kind != reflect.String {
			t.Errorf("bounds.%s wire value must be a JSON string, got %+v", name, bound)
		}
	}
}

func TestCheckStrictJSON_RefusesAKeyThatBindsOnlyCaseInsensitively(t *testing.T) {
	schema := jsonSchemaOf(adminstore.DimensionalMeter{})
	for _, tc := range []struct{ name, body, want string }{
		{"an alias at the top", `{"Meter":"x"}`, `is not the exact field name "meter"`},
		{"an unknown key", `{"extra":1}`, `unknown JSON field "extra"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStrictJSON([]byte(tc.body), schema)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("checkStrictJSON(%q) = %v, want %q", tc.body, err, tc.want)
			}
		})
	}
	if err := checkStrictJSON([]byte(`{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement"}`), schema); err != nil {
		t.Errorf("exact field names must pass: %v", err)
	}
}

func TestCheckStrictJSON_RefusesWrongShapesAndBoundsWalkDepth(t *testing.T) {
	for _, body := range []string{
		`{"components":[{"event_time":{}}]}`,
		`{"components":[{"coverage_meters":[[[[[[[[[0]]]]]]]]]}]}`,
	} {
		if err := checkStrictJSON([]byte(body), dimensionalObservationsSchema); err == nil {
			t.Errorf("checkStrictJSON(%q) accepted a container where a typed scalar was expected", body)
		}
	}

	deep := `{"x":` + strings.Repeat("[", maxDimensionalJSONDepth) + "0" + strings.Repeat("]", maxDimensionalJSONDepth) + "}"
	allocations := testing.AllocsPerRun(10, func() {
		if err := checkStrictJSON([]byte(deep), nil); err == nil || !strings.Contains(err.Error(), "nesting exceeds") {
			t.Fatalf("checkStrictJSON returned %v, want bounded-depth refusal", err)
		}
	})
	if allocations > 100 {
		t.Errorf("bounded-depth walk used %.0f allocations for a %d-byte input", allocations, len(deep))
	}
}

// An empty object holds no key, so the walk must not allocate a key set
// for it. Of two bodies of the same length, the one with empty objects
// may not allocate one set more per object than the one with empty
// arrays: each container costs one frame on the walk's stack, and only a
// key needs a key set. The decoder's own overhead differs by a constant
// allocation between the two spellings, so the bound stays well below
// one allocation per object.
func TestCheckStrictJSON_EmptyObjectAllocatesNoKeySet(t *testing.T) {
	const count = 1000
	objects := []byte(`{"a":[` + strings.Repeat(`{},`, count-1) + `{}]}`)
	arrays := []byte(`{"a":[` + strings.Repeat(`[],`, count-1) + `[]]}`)
	if len(objects) != len(arrays) {
		t.Fatalf("the two bodies must be of equal length, got %d and %d bytes", len(objects), len(arrays))
	}
	walk := func(raw []byte) func() {
		return func() {
			if err := checkStrictJSON(raw, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	withObjects := testing.AllocsPerRun(10, walk(objects))
	withArrays := testing.AllocsPerRun(10, walk(arrays))
	t.Logf("walk allocations: %d empty objects %.1f, as many empty arrays %.1f", count, withObjects, withArrays)
	if excess := withObjects - withArrays; excess >= count/100 {
		t.Errorf("%d empty objects allocate %.0f times more than as many empty arrays of the same length: a key set belongs to the first key, not to the frame", count, excess)
	}
}
