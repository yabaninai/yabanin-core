package migrate

import (
	"slices"
	"strings"
	"testing"
)

// TestRegistryRowDetectorReadsTokens pins the statements a text match misses:
// a comment inside a statement, a TRUNCATE whose later target is the registry
// and dynamic SQL inside a literal.
func TestRegistryRowDetectorReadsTokens(t *testing.T) {
	flagged := []struct {
		name, sql string
		want      []string
	}{
		{"block comment between keywords",
			"DELETE /* cleanup */ FROM public.models_registry WHERE NOT enabled;",
			[]string{"DELETE FROM models_registry"}},
		{"block comment before the table",
			"DELETE FROM /* operator rows */ models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"block comment across lines",
			"INSERT /* the\n  examples */ INTO models_registry (model_name) VALUES ('a');",
			[]string{"INSERT INTO models_registry"}},
		{"TRUNCATE with a later target",
			"TRUNCATE TABLE other_table, public.models_registry;",
			[]string{"TRUNCATE models_registry"}},
		{"TRUNCATE through quoted names and ONLY",
			`TRUNCATE "other_table", ONLY "public"."models_registry" CASCADE;`,
			[]string{"TRUNCATE models_registry"}},
		{"TRUNCATE naming the registry twice",
			"TRUNCATE models_registry, public.models_registry;",
			[]string{"TRUNCATE models_registry", "TRUNCATE models_registry"}},
		{"INSERT with a block comment after ONLY",
			"INSERT INTO ONLY /* x */ models_registry DEFAULT VALUES;",
			[]string{"INSERT INTO models_registry"}},
		{"COPY with block comments and a column list",
			"COPY /* dump */ public.models_registry (id) /* cols */ FROM stdin;",
			[]string{"COPY models_registry FROM"}},
		{"dynamic SQL in a string literal",
			"DO $$ BEGIN EXECUTE 'DELETE FROM models_registry WHERE NOT enabled'; END $$;",
			[]string{"DELETE FROM models_registry"}},
		{"statement in a dollar-quoted body",
			"CREATE FUNCTION f() RETURNS void LANGUAGE sql AS $body$ DELETE FROM public.models_registry; $body$;",
			[]string{"DELETE FROM models_registry"}},
	}
	for _, tc := range flagged {
		t.Run(tc.name, func(t *testing.T) {
			if got := reportedClasses(registryRowStatements(tc.sql)); !slices.Equal(got, tc.want) {
				t.Errorf("detector must report %v, got %v", tc.want, got)
			}
		})
	}

	// "MODELS_REGISTRY" is another table: a quoted name does not fold.
	quiet := []struct{ name, sql string }{
		{"block comment prose", "/* TRUNCATE models_registry; */\nSELECT 1;"},
		{"nested block comment prose", "/* a /* TRUNCATE models_registry; */ still prose */\nSELECT 1;"},
		{"TRUNCATE of other tables", "TRUNCATE TABLE other_table, another_schema.models_registry;"},
		{"differently cased quoted name", `DELETE FROM "MODELS_REGISTRY";`},
		{"longer name after a quoted schema", `DELETE FROM "public".MODELS_REGISTRY_HISTORY;`},
	}
	for _, tc := range quiet {
		t.Run(tc.name, func(t *testing.T) {
			if hits := registryRowStatements(tc.sql); len(hits) > 0 {
				t.Errorf("detector must stay quiet, got %v", hits)
			}
		})
	}
}

// reportedClasses strips the line positions from the detector's report.
func reportedClasses(statements []string) []string {
	var classes []string
	for _, s := range statements {
		classes = append(classes, strings.SplitN(s, " at line ", 2)[0])
	}
	return classes
}
