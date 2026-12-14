package migrate

import (
	"slices"
	"strings"
	"testing"
)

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
		{"line comment before the statement",
			"-- note\nDELETE FROM public.models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"TRUNCATE with a later target",
			"TRUNCATE TABLE other_table, public.models_registry;",
			[]string{"TRUNCATE models_registry"}},
		{"TRUNCATE with the registry last of three",
			"TRUNCATE a, b, models_registry CASCADE;",
			[]string{"TRUNCATE models_registry"}},
		{"TRUNCATE through quoted names and ONLY",
			`TRUNCATE "other_table", ONLY "public"."models_registry" CASCADE;`,
			[]string{"TRUNCATE models_registry"}},
		{"TRUNCATE through ONLY in parentheses",
			"TRUNCATE ONLY (public.models_registry), other_table;",
			[]string{"TRUNCATE models_registry"}},
		{"TRUNCATE after an inheritance asterisk",
			"TRUNCATE a *, models_registry;",
			[]string{"TRUNCATE models_registry"}},
		{"statement after a COPY data block",
			"COPY notes (body) FROM stdin;\nhello\n\\.\nDELETE FROM models_registry;\n",
			[]string{"DELETE FROM models_registry"}},
		{"TRUNCATE naming the registry twice",
			"TRUNCATE models_registry, public.models_registry;",
			[]string{"TRUNCATE models_registry", "TRUNCATE models_registry"}},
		{"INSERT with a block comment after ONLY",
			"INSERT INTO ONLY /* x */ models_registry DEFAULT VALUES;",
			[]string{"INSERT INTO models_registry"}},
		{"INSERT into ONLY in parentheses",
			"INSERT INTO ONLY (models_registry) DEFAULT VALUES;",
			[]string{"INSERT INTO models_registry"}},
		{"COPY with block comments and a column list",
			"COPY /* dump */ public.models_registry (id) /* cols */ FROM stdin;",
			[]string{"COPY models_registry FROM"}},
		{"DELETE through ONLY in parentheses",
			"DELETE FROM ONLY (public.models_registry) WHERE NOT enabled;",
			[]string{"DELETE FROM models_registry"}},
		{"DELETE with the inheritance asterisk",
			"DELETE FROM ONLY models_registry * WHERE NOT enabled;",
			[]string{"DELETE FROM models_registry"}},
		{"DELETE as a data-modifying CTE",
			"WITH gone AS (DELETE FROM models_registry RETURNING 1) SELECT count(*) FROM gone;",
			[]string{"DELETE FROM models_registry"}},
		{"DELETE after a WITH body",
			"WITH x AS (SELECT 1) DELETE FROM models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"MERGE whose target is the registry",
			"MERGE INTO public.models_registry AS m USING (VALUES (1)) AS s(id) ON m.id = s.id WHEN MATCHED THEN DELETE;",
			[]string{"MERGE INTO models_registry"}},
		{"dynamic SQL in a string literal",
			"DO $$ BEGIN EXECUTE 'DELETE FROM models_registry WHERE NOT enabled'; END $$;",
			[]string{"DELETE FROM models_registry"}},
		{"escaped quotes in dynamic SQL",
			`DO $$ BEGIN EXECUTE E'DELETE FROM \"models_registry\"'; END $$;`,
			[]string{"DELETE FROM models_registry"}},
		{"statement in a dollar-quoted body",
			"DO $$ BEGIN TRUNCATE models_registry; END $$;",
			[]string{"TRUNCATE models_registry"}},
		{"statement in a tagged dollar-quoted body",
			"CREATE FUNCTION f() RETURNS void LANGUAGE sql AS $body$ DELETE FROM public.models_registry; $body$;",
			[]string{"DELETE FROM models_registry"}},
		{"EXPLAIN ANALYZE of a delete",
			"EXPLAIN ANALYZE DELETE FROM public.models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"EXPLAIN options that analyze",
			"EXPLAIN (ANALYZE, BUFFERS) DELETE FROM models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"delete inside an SQL-standard function body",
			"CREATE FUNCTION f() RETURNS void LANGUAGE sql BEGIN ATOMIC DELETE FROM models_registry; END",
			[]string{"DELETE FROM models_registry"}},
		{"three-part name",
			"DELETE FROM db.public.models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"statement after a COPY header split over lines",
			"COPY notes (body)\n  FROM stdin;\nit's \"odd\n\\.\nDELETE FROM models_registry;\n",
			[]string{"DELETE FROM models_registry"}},
		{"COPY spelled inside a literal",
			"SELECT $s$\nCOPY notes FROM stdin;\n$s$;\nDELETE FROM models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"line comment ended by a carriage return",
			"-- note\rDELETE FROM models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"non-ASCII dollar tag",
			"DO $é$ DELETE FROM models_registry; $é$;",
			[]string{"DELETE FROM models_registry"}},
		{"literals joined by a newline",
			"DO $$ BEGIN EXECUTE 'DELETE FROM'\n' models_registry'; END $$;",
			[]string{"DELETE FROM models_registry"}},
		{"unqualified name under another search_path",
			"SET search_path TO archive; DELETE FROM models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"MERGE with a changing action beside DO NOTHING",
			"MERGE INTO models_registry AS m USING (VALUES (1)) AS s(id) ON m.id = s.id WHEN MATCHED AND m.off THEN DO NOTHING WHEN MATCHED THEN DELETE;",
			[]string{"MERGE INTO models_registry"}},
		{"rule action in parentheses",
			"CREATE RULE sweep_insert AS ON INSERT TO sweep DO ALSO (DELETE FROM public.models_registry);",
			[]string{"DELETE FROM models_registry"}},
		{"rule action without parentheses",
			"CREATE RULE sweep_insert AS ON INSERT TO sweep DO INSTEAD DELETE FROM public.models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"deletion after a variable named copy",
			"DO $body$\nDECLARE copy bigint;\nBEGIN\n  copy := (SELECT count(*) FROM stdin);\n  DELETE FROM public.models_registry;\nEND\n$body$;",
			[]string{"DELETE FROM models_registry"}},
		{"deletion after a COPY of a query",
			"COPY (SELECT body FROM stdin) TO '/tmp/notes.txt';\nDELETE FROM public.models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"COPY with options and a WHERE clause",
			"COPY notes (body) FROM stdin WITH (FORMAT csv) WHERE body <> '' ;\nTRUNCATE models_registry;\n\\.\nDELETE FROM models_registry;\n",
			[]string{"DELETE FROM models_registry"}},
		{"literals joined in the middle of a name",
			"DO $$ BEGIN EXECUTE 'DELETE FROM public.models_'\n'registry'; END; $$;",
			[]string{"DELETE FROM models_registry"}},
		{"MERGE arm after a column named case",
			`MERGE INTO public.models_registry AS m USING (SELECT 1 AS id, true AS "case") AS s ON m.id = s.id WHEN MATCHED AND false THEN DO NOTHING WHEN MATCHED AND s.case THEN DELETE;`,
			[]string{"MERGE INTO models_registry"}},
		{"statement after a COPY from stdin under a Unicode-escaped name",
			"COPY U&\"notes\" FROM stdin;\n$$\n\\.\nDELETE FROM public.models_registry;\n",
			[]string{"DELETE FROM models_registry"}},
		{"statement after a CRLF COPY block with a marker look-alike",
			"COPY notes (body) FROM stdin;\r\nTRUNCATE models_registry;\\.\r\n\\.\r\nDELETE FROM models_registry;\r\n",
			[]string{"DELETE FROM models_registry"}},
		{"escaped quotes in a continued escape literal",
			"DO $$ BEGIN EXECUTE E'DELETE FROM '\n'\\\"models_registry\\\"'; END $$;",
			[]string{"DELETE FROM models_registry"}},
		{"registry spelled as a Unicode-escaped name without escapes",
			`DELETE FROM U&"models_registry";`,
			[]string{"DELETE FROM models_registry"}},
		{"MERGE arm after an alias named end",
			`MERGE INTO public.models_registry AS m USING (VALUES (1)) AS s(id) ON m.id = s.id WHEN MATCHED AND false THEN DO NOTHING WHEN MATCHED AND EXISTS (SELECT 1 AS end) THEN DELETE;`,
			[]string{"MERGE INTO models_registry"}},
		{"statement after a COPY with a UESCAPE suffix",
			"COPY U&\"notes\" UESCAPE '!' FROM stdin;\n$$\n\\.\nDELETE FROM public.models_registry;\n",
			[]string{"DELETE FROM models_registry"}},
		{"escaped quotes in the third fragment of a continued escape literal",
			"DO $$ BEGIN EXECUTE E'DELETE '\n'FROM '\n'\\\"models_registry\\\"'; END $$;",
			[]string{"DELETE FROM models_registry"}},
		{"EXPLAIN with analyze given twice",
			"EXPLAIN (ANALYZE 'false', ANALYZE true) DELETE FROM public.models_registry;",
			[]string{"DELETE FROM models_registry"}},
		{"MERGE arm after an alias named case and a column named end",
			`MERGE INTO public.models_registry AS m USING (SELECT 1 AS id, true AS "end") AS s ON m.id = s.id WHEN MATCHED AND false THEN DO NOTHING WHEN MATCHED AND EXISTS (SELECT 1 AS case) AND s.end THEN DELETE;`,
			[]string{"MERGE INTO models_registry"}},
		{"statement after a COPY whose schema carries UESCAPE",
			"COPY U&\"public\" UESCAPE '!' .notes (body) FROM stdin;\n$$\n\\.\nDELETE FROM public.models_registry;\n",
			[]string{"DELETE FROM models_registry"}},
		{"COPY from a file under a UESCAPE name",
			`COPY U&"models_registry" UESCAPE '!' FROM '/tmp/registry.csv';`,
			[]string{"COPY models_registry FROM"}},
	}
	for _, tc := range flagged {
		t.Run(tc.name, func(t *testing.T) {
			if got := reportedClasses(registryRowStatements(tc.sql)); !slices.Equal(got, tc.want) {
				t.Errorf("detector must report %v, got %v", tc.want, got)
			}
		})
	}

	quiet := []struct{ name, sql string }{
		{"block comment prose", "/* TRUNCATE models_registry; */\nSELECT 1;"},
		{"nested block comment prose", "/* a /* TRUNCATE models_registry; */ still prose */\nSELECT 1;"},
		{"TRUNCATE of other tables", "TRUNCATE TABLE other_table, another_schema.models_registry;"},
		{"differently cased quoted name", `DELETE FROM "MODELS_REGISTRY";`},
		{"longer name after a quoted schema", `DELETE FROM "public".MODELS_REGISTRY_HISTORY;`},
		{"differently cased quoted schema", `DELETE FROM "PUBLIC".models_registry;`},
		{"identifier continuing with a dollar sign", "DELETE FROM models_registry$archive;"},
		{"look-alike letter in an unquoted name", "DELETE FROM models_regiſtry;"},
		{"registry name as a schema", "DELETE FROM models_registry.history;"},
		{"identifiers in a select list", "SELECT truncate, models_registry FROM (VALUES (1,2)) AS t(truncate, models_registry);"},
		{"COPY data of another table", "COPY notes (body) FROM stdin;\nDELETE FROM models_registry;\n\\.\n"},
		{"doubled quote inside a quoted identifier", `SELECT 1 AS "x""TRUNCATE models_registry";`},
		{"reference action", "CREATE TABLE t (id int REFERENCES models_registry ON DELETE CASCADE);"},
		{"MERGE reading the registry", "MERGE INTO other AS o USING models_registry AS r ON o.id = r.id WHEN MATCHED THEN DELETE;"},
		{"TRUNCATE inside a derived table", "SELECT * FROM (truncate models_registry CROSS JOIN t);"},
		{"plain EXPLAIN runs nothing", "EXPLAIN (VERBOSE) DELETE FROM models_registry;"},
		{"comment text", "COMMENT ON TABLE notes IS 'DELETE FROM models_registry;';"},
		{"MERGE whose every action does nothing", "MERGE INTO models_registry AS m USING (VALUES (1)) AS s(id) ON m.id = s.id WHEN MATCHED THEN DO NOTHING;"},
		{"COPY rows with odd quotes", "COPY notes (body) FROM stdin;\nit's \"odd\nTRUNCATE models_registry;\n\\.\n"},
		{"COPY rows ending at a marker look-alike", "COPY notes (body) FROM stdin;\nTRUNCATE models_registry;\\.\n\\.\nDELETE FROM other;\n"},
		{"EXPLAIN with analyze switched off", "EXPLAIN (ANALYZE FALSE) DELETE FROM models_registry;"},
		{"plain EXPLAIN of a WITH body", "EXPLAIN (VERBOSE) WITH x AS (SELECT 1) DELETE FROM models_registry;"},
		{"plain EXPLAIN of a data-modifying CTE", "EXPLAIN WITH gone AS (DELETE FROM models_registry RETURNING 1) SELECT count(*) FROM gone;"},
		{"EXPLAIN analyze without a statement", "EXPLAIN ANALYZE"},
		{"EXPLAIN with an unclosed option group", "EXPLAIN (ANALYZE"},
		{"comment on a function", "COMMENT ON FUNCTION f(integer) IS 'DELETE FROM public.models_registry;';"},
		{"comment text continued on the next line", "COMMENT ON TABLE public.models_registry IS 'Operator rows. '\n'DELETE FROM public.models_registry;';"},
		{"MERGE whose ON clause holds a CASE", "MERGE INTO models_registry AS m USING (VALUES (1)) AS s(id) ON CASE WHEN s.id = 1 THEN true ELSE false END WHEN MATCHED THEN DO NOTHING;"},
		{"MERGE whose WHEN condition holds a CASE", "MERGE INTO models_registry AS m USING (VALUES (1)) AS s(id) ON m.id = s.id WHEN MATCHED AND CASE WHEN m.off THEN true ELSE false END THEN DO NOTHING;"},
		{"alias column list after a derived table", "SELECT * FROM (VALUES (1)) truncate(models_registry);"},
		{"alias column list after a table named atomic", "SELECT * FROM atomic truncate(models_registry);"},
		{"COPY spelled inside a single-quoted literal", "SELECT 'COPY notes FROM stdin;';\nDELETE FROM other;"},
		{"EXPLAIN with analyze off spelled as a string", "EXPLAIN (ANALYZE 'false') DELETE FROM public.models_registry;"},
		{"MERGE whose only arm follows a column named case", `MERGE INTO models_registry AS m USING (SELECT 1 AS id, true AS "case") AS s ON m.id = s.id WHEN MATCHED AND s.case THEN DO NOTHING;`},
		{"registry spelled with a Unicode escape inside its name", `DELETE FROM U&"models_regi\0073try";`},
		{"EXPLAIN with analyze off spelled as 00", "EXPLAIN (ANALYZE 00) DELETE FROM public.models_registry;"},
		{"typed alias column after AS MATERIALIZED", "SELECT * FROM json_to_record('{}') AS materialized(truncate models_registry);"},
		{"typed alias column with a Unicode-escaped type", `SELECT * FROM json_to_record('{}') AS materialized(truncate U&"models_registry");`},
	}
	for _, tc := range quiet {
		t.Run(tc.name, func(t *testing.T) {
			if hits := registryRowStatements(tc.sql); len(hits) > 0 {
				t.Errorf("detector must stay quiet, got %v", hits)
			}
		})
	}
}

func TestRegistryRowDetectorReportsSourceLines(t *testing.T) {
	for _, tc := range []struct{ name, sql, want string }{
		{"after a line comment", "-- note\nDELETE FROM public.models_registry;", "DELETE FROM models_registry at line 2"},
		{"after a CRLF comment", "-- note\r\nDELETE FROM public.models_registry;", "DELETE FROM models_registry at line 2"},
		{"after a comment ended by a carriage return", "-- note\rDELETE FROM public.models_registry;", "DELETE FROM models_registry at line 2"},
		{"after a COPY header split over lines", "COPY notes (body)\n  FROM stdin;\nit's \"odd\n\\.\nDELETE FROM models_registry;\n", "DELETE FROM models_registry at line 5"},
		{"inside a literal on its third line", "DO $$\nBEGIN\nEXECUTE 'DELETE FROM models_registry';\nEND $$;", "DELETE FROM models_registry at line 3"},
		{"inside the second fragment of a continued literal", "DO $$\nBEGIN\nEXECUTE 'DELETE FROM '\n'models_registry';\nEND $$;", "DELETE FROM models_registry at line 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := registryRowStatements(tc.sql); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("detector must report [%s], got %v", tc.want, got)
			}
		})
	}
}

func reportedClasses(statements []string) []string {
	var classes []string
	for _, s := range statements {
		classes = append(classes, strings.SplitN(s, " at line ", 2)[0])
	}
	return classes
}
