package migrate

import (
	"strings"
	"testing"
)

// A fresh install ships no models_registry rows: the registry lists only what
// an operator configures, and no shipped up migration may bring a regional
// example model back. Such a model stays configurable only while its vendor
// adapter is admitted at head. This file pins the structural half against the
// embedded SQL (no database); TestRun_RegionalModelExplicitSetup is the live
// half.

// regionalExampleModels are regional example names a migration must not
// reference; tests reuse them as operator-owned rows.
var regionalExampleModels = []string{"taide-large", "allam-7b", "fpt-llm-45b", "apertus-7b"}

// regionalVendorAdapters are regional vendor adapters that must stay admitted
// beside `custom`, the adapter of regionalExampleModels.
var regionalVendorAdapters = []string{
	"sakana", "sarvam", "krutrim", "naver", "mistral", "yandex", "sber", "falcon", "jais",
}

// TestRegionalModelsMigration_NotSeededAdaptersKept: no shipped up migration
// brings a regional example model back, and the regional adapters remain
// admitted so an operator can add such a model explicitly.
func TestRegionalModelsMigration_NotSeededAdaptersKept(t *testing.T) {
	ups := scanEmbeddedUpMigrations(t)

	// By name, so a seed cannot hide in a VALUES list, a function body or a
	// statement form the registry-row detector does not know. The name is
	// matched anywhere in a file, so unrelated data that quotes it is
	// reported too.
	for _, u := range ups {
		for _, model := range regionalExampleModels {
			if strings.Contains(u.content, "'"+model+"'") {
				t.Errorf("%s still references the regional example %q: such a model comes from the operator, not a migration",
					u.name, model)
			}
		}
	}
	if violations := registryRowViolations(ups); len(violations) > 0 {
		t.Fatalf("up migrations must not seed or delete models_registry rows:\n%s", strings.Join(violations, "\n"))
	}

	admitted := admittedRegistryProviders(t, ups)
	for _, model := range regionalExampleModels {
		adapter, retired := retiredExampleAdapters[model]
		if !retired {
			t.Fatalf("regional example %q is missing from the retired inventory", model)
		}
		if !admitted[adapter] {
			t.Errorf("adapter %q of the retired regional row %s is no longer admitted", adapter, model)
		}
	}
	for _, adapter := range regionalVendorAdapters {
		if !admitted[adapter] {
			t.Errorf("regional vendor adapter %q is no longer admitted", adapter)
		}
	}
}
