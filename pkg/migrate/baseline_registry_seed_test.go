package migrate

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// A fresh install lists only the models an operator configures: the baseline
// ships no models_registry rows, and no shipped up migration may add example
// rows (every upgrade would reinstall them) or remove rows (operator-owned
// and operator-disabled models on existing installations must survive).

// retiredExampleAdapters maps each example row the baseline used to ship to
// its provider adapter. The adapters must stay admitted so an operator can
// add such a model explicitly, and the names stand in for operator-owned
// rows when a test models an installation that predates the removal.
var retiredExampleAdapters = map[string]string{
	"local-vllm-llama3-70b": "vllm",
	"local-ollama-mistral":  "ollama",
	"local-tgi-falcon":      "tgi",
	"sakana-evo":            "sakana",
	"sarvam-mistral-large":  "sarvam",
	"krutrim-1":             "krutrim",
	"naver-hyperclovax":     "naver",
	"mistral-large":         "mistral",
	"yandexgpt":             "yandex",
	"gigachat":              "sber",
	"falcon-180b":           "falcon",
	"jais-30b":              "jais",
	"qwen-max":              "openai-compat",
	"deepseek-chat":         "openai-compat",
	"local-llama3-70b":      "vllm",
	"local-mistral-7b":      "vllm",
	"local-mixtral-8x7b":    "vllm",
	"taide-large":           "custom",
	"allam-7b":              "custom",
	"fpt-llm-45b":           "custom",
	"apertus-7b":            "custom",
}

// retiredExampleModels returns the retired example names in stable order.
func retiredExampleModels() []string {
	return slices.Sorted(maps.Keys(retiredExampleAdapters))
}

// registryTableRe names models_registry as one whole identifier, quoted or
// not, with an optional public schema. A longer name is no match in either
// spelling: models_registry_history and "models_registry-history".
const registryTableRe = `(?:(?:"?public"?\.)?models_registry\b|(?:"?public"?\.)?"models_registry")`

// registryRowStatementRes matches the statement classes that add rows to
// models_registry or remove existing ones. It reads statement text, not
// parsed SQL: a statement assembled at runtime is not seen, and a trailing
// comment or string literal that spells one is reported. pg_dump's
// COPY ... FROM form is included so a regenerated baseline cannot
// reintroduce rows unnoticed; COPY ... TO reads the table and is no match.
var registryRowStatementRes = []struct {
	class string
	re    *regexp.Regexp
}{
	{"INSERT INTO models_registry", regexp.MustCompile(`(?i)\bINSERT\s+INTO\s+(?:ONLY\s+)?` + registryTableRe)},
	{"COPY models_registry FROM", regexp.MustCompile(`(?i)\bCOPY\s+` + registryTableRe + `(?:\s*\([^)]*\))?\s+FROM\b`)},
	{"DELETE FROM models_registry", regexp.MustCompile(`(?i)\bDELETE\s+FROM\s+(?:ONLY\s+)?` + registryTableRe)},
	{"TRUNCATE models_registry", regexp.MustCompile(`(?i)\bTRUNCATE\s+(?:TABLE\s+)?(?:ONLY\s+)?` + registryTableRe)},
}

// registryRowStatements returns the registry row-inserting or row-deleting
// statements in SQL, each as "class at line N" of the comment-stripped text.
func registryRowStatements(sql string) []string {
	stripped := stripSQLLineComments(sql)
	var hits []string
	for _, s := range registryRowStatementRes {
		for _, loc := range s.re.FindAllStringIndex(stripped, -1) {
			hits = append(hits, fmt.Sprintf("%s at line %d",
				s.class, 1+strings.Count(stripped[:loc[0]], "\n")))
		}
	}
	sort.Strings(hits)
	return hits
}

// registryRowViolations lists the seed/delete statements in the given up
// migrations, qualified by file name.
func registryRowViolations(ups []upMigration) []string {
	var violations []string
	for _, u := range ups {
		for _, hit := range registryRowStatements(u.content) {
			violations = append(violations, u.name+": "+hit)
		}
	}
	return violations
}

// TestUpMigrationsNeverSeedOrDeleteRegistryRows fails when any shipped up
// migration adds rows to models_registry or removes existing ones.
func TestUpMigrationsNeverSeedOrDeleteRegistryRows(t *testing.T) {
	ups := scanEmbeddedUpMigrations(t)
	if !slices.ContainsFunc(ups, func(u upMigration) bool { return u.version == "0001" }) {
		t.Fatalf("the baseline 0001 up migration must be part of the scanned set, got %d files", len(ups))
	}
	if violations := registryRowViolations(ups); len(violations) > 0 {
		t.Fatalf("up migrations must not seed or delete models_registry rows "+
			"(a fresh install lists only operator-configured models; existing rows are operator-owned):\n%s",
			strings.Join(violations, "\n"))
	}
}

// TestRegistryRowDetectorCatchesSeedAndDelete is the sensitivity arm: the
// guard above must fail on the retired seed shape and on every removal
// class, and stay quiet for unrelated tables and comment prose.
func TestRegistryRowDetectorCatchesSeedAndDelete(t *testing.T) {
	// A row exactly as the baseline used to ship it.
	const retiredYandexRow = "INSERT INTO public.models_registry VALUES (19, 'yandexgpt', 'YandexGPT', 'smart', 'https://llm.api.cloud.yandex.net', NULL, false, '2026-09-07 01:08:06.402249+00', '2026-09-07 01:08:06.402249+00', 'yandex', NULL, '{}', '{}', NULL, 1, 1, 'GLOBAL', '', 'RU', 'RU', 'full', 'RU', NULL, false);"

	flagged := []struct{ name, sql, want string }{
		{"retired baseline seed row", retiredYandexRow, "INSERT INTO models_registry"},
		{"lower-case unqualified multi-row insert", "insert into models_registry (model_name) values ('a'), ('b');", "INSERT INTO models_registry"},
		{"statement split across lines", "INSERT INTO public.models_registry\n    (model_name) VALUES ('a');", "INSERT INTO models_registry"},
		{"pg_dump COPY form", "COPY public.models_registry (id, model_name) FROM stdin;\n19\tyandexgpt\n\\.\n", "COPY models_registry FROM"},
		{"COPY without a column list", "COPY models_registry FROM stdin;\n19\tyandexgpt\n\\.\n", "COPY models_registry FROM"},
		{"deleting operator-disabled models", "DELETE FROM models_registry WHERE enabled = false;", "DELETE FROM models_registry"},
		{"deleting through a quoted name", `DELETE FROM public."models_registry" WHERE NOT enabled;`, "DELETE FROM models_registry"},
		{"truncating the registry", "TRUNCATE public.models_registry;", "TRUNCATE models_registry"},
		{"truncating through quoted names", `TRUNCATE "public"."models_registry";`, "TRUNCATE models_registry"},
		{"insert through a quoted schema and table", `INSERT INTO "public"."models_registry" (model_name) VALUES ('a');`, "INSERT INTO models_registry"},
		{"COPY through a quoted table", `COPY "models_registry" FROM stdin;`, "COPY models_registry FROM"},
		{"COPY through a quoted schema", `COPY "public".models_registry FROM stdin;`, "COPY models_registry FROM"},
	}
	for _, tc := range flagged {
		hits := registryRowStatements(tc.sql)
		if len(hits) != 1 || !strings.Contains(hits[0], tc.want) {
			t.Errorf("%s: detector must report %q, got %v", tc.name, tc.want, hits)
		}
	}

	quiet := []struct{ name, sql string }{
		{"price catalog seed", "INSERT INTO public.models_pricing VALUES (1, 'openai', 'gpt-4o', 2.500000, 10.000000, 3.750000, 1.250000, now(), NULL, 'seed', NULL, NULL);"},
		{"org-scoped custom models", "INSERT INTO org_custom_models (org_id, model_name) VALUES (1, 'a');"},
		{"provider jurisdiction stub", "INSERT INTO public.provider_jurisdictions (provider) VALUES ('bedrock');"},
		{"registry-adjacent table", "INSERT INTO models_registry_history (id) VALUES (1);"},
		{"quoted adjacent table", `INSERT INTO "models_registry_history" (id) VALUES (1);`},
		{"quoted longer name", `DELETE FROM "models_registry-history";`},
		{"COPY ... TO reads the table", "COPY public.models_registry (id, model_name) TO stdout;"},
		{"COPY ... TO through a quoted name", `COPY "models_registry" (id) TO stdout;`},
		{"comment prose", "-- DELETE FROM models_registry WHERE enabled = false;\nSELECT 1;"},
	}
	for _, tc := range quiet {
		if hits := registryRowStatements(tc.sql); len(hits) > 0 {
			t.Errorf("%s: detector must stay quiet, got %v", tc.name, hits)
		}
	}
}

// TestBaselineKeepsRegistrySchemaAndPricingCatalog guards the other half of
// the removal: dropping the example rows must not touch the registry schema
// or the price catalog the operator's configured models are priced from.
func TestBaselineKeepsRegistrySchemaAndPricingCatalog(t *testing.T) {
	baseline := jointEmbeddedSQL(t, 1, "up", "init")

	for _, stmt := range []string{"CREATE TABLE public.models_registry (", "CREATE TABLE public.models_pricing ("} {
		if !strings.Contains(baseline, stmt) {
			t.Errorf("baseline must keep %q", stmt)
		}
	}
	if got := strings.Count(baseline, "INSERT INTO public.models_pricing VALUES ("); got != 9 {
		t.Errorf("baseline price catalog: got %d seed rows, want 9", got)
	}
	for _, anchor := range []string{"VALUES (1, 'openai', 'gpt-4o',", "VALUES (9, 'anthropic', 'claude-3.5-sonnet',"} {
		if !strings.Contains(baseline, anchor) {
			t.Errorf("baseline price catalog lost the anchor %q", anchor)
		}
	}
}

var (
	// chkProviderRe captures the admitted-provider array of one
	// chk_provider definition, in the dump and the ALTER TABLE form alike.
	chkProviderRe = regexp.MustCompile(`(?s)\bCONSTRAINT\s+chk_provider\s+CHECK\s*\(\(\s*provider\s*=\s*ANY\s*\(ARRAY\[(.*?)\]\)\s*\)\s*\)`)
	// sqlTextLiteralRe matches one text literal of such an array.
	sqlTextLiteralRe = regexp.MustCompile(`'((?:[^']|'')*)'::text`)
)

// admittedRegistryProviders returns the provider adapters the registry's
// chk_provider constraint admits at head: the last definition across the up
// migrations in version order, because each redefinition follows a DROP.
func admittedRegistryProviders(t *testing.T, ups []upMigration) map[string]bool {
	t.Helper()
	admitted := map[string]bool{}
	defined := false
	for _, u := range ups {
		for _, m := range chkProviderRe.FindAllStringSubmatch(stripSQLLineComments(u.content), -1) {
			defined = true
			clear(admitted)
			for _, lit := range sqlTextLiteralRe.FindAllStringSubmatch(m[1], -1) {
				admitted[lit[1]] = true
			}
		}
	}
	if !defined {
		t.Fatal("no chk_provider definition found in the embedded up migrations")
	}
	return admitted
}

// TestRetiredModelAdaptersStayAdmitted keeps the "Add model" choice intact:
// every adapter a retired example row used is still admitted at head, so an
// operator can configure the same model explicitly.
func TestRetiredModelAdaptersStayAdmitted(t *testing.T) {
	admitted := admittedRegistryProviders(t, scanEmbeddedUpMigrations(t))
	for _, model := range retiredExampleModels() {
		if adapter := retiredExampleAdapters[model]; !admitted[adapter] {
			t.Errorf("adapter %q (retired row %s) is no longer admitted by chk_provider", adapter, model)
		}
	}
}

// TestAdmittedRegistryProviders_FollowsTheLastDefinition is the sensitivity
// arm of the constraint parser: it must track a redefinition and notice a
// narrowed vocabulary.
func TestAdmittedRegistryProviders_FollowsTheLastDefinition(t *testing.T) {
	define := func(providers ...string) string {
		var lits []string
		for _, p := range providers {
			lits = append(lits, "'"+p+"'::text")
		}
		return "-- prose\nALTER TABLE public.models_registry\n    ADD CONSTRAINT chk_provider CHECK ((provider = ANY (ARRAY[" +
			strings.Join(lits, ", ") + "])));\n"
	}
	ups := []upMigration{
		{version: "0001", name: "0001_a.up.sql", content: define("custom", "yandex")},
		{version: "0005", name: "0005_b.up.sql", content: define("custom", "yandex", "azure-openai")},
	}
	want := map[string]bool{"custom": true, "yandex": true, "azure-openai": true}
	if admitted := admittedRegistryProviders(t, ups); !maps.Equal(admitted, want) {
		t.Fatalf("the last chk_provider definition must win, got %v", admitted)
	}

	narrowed := admittedRegistryProviders(t, append(slices.Clone(ups),
		upMigration{version: "0006", name: "0006_c.up.sql", content: define("custom")}))
	if want := map[string]bool{"custom": true}; !maps.Equal(narrowed, want) {
		t.Fatalf("a redefinition that drops an adapter must be visible, got %v", narrowed)
	}
}
