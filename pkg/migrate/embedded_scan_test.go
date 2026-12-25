package migrate

import (
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The squashed baseline's final-shape guard, recorded in migrations/README.md
// as an always-on structural check (same posture as mirror_numbering_test.go
// for the mirror+numbering contract).
//
// The owner decision of 2026-12-25 collapsed the 45-migration chain into the
// single 0001_init pair carrying the final clean DDL: direct CREATE/INSERT in
// dependency order, no ALTER TABLE ADD/DROP/ALTER COLUMN evolution, no
// backfill UPDATEs, no expand-contract staging. The expand-contract upgrade
// discipline (phase markers, contract citations, pre-policy exemptions) was
// retired with the chain it governed — there are no upgrade steps left to
// classify. This file keeps the enforcement domain honest: the one shipped up
// migration IS the baseline itself (a pg_dump of the squashed history), so it
// must contain none of the destructive or evolution statement classes an
// incremental up migration could carry.
//
// The destructive scan is a best-effort lexical pass over comment-stripped
// SQL: it is biased toward false positives over false negatives, so a
// destructive edit worded as prose inside a live statement still trips it.

// upMigration is one embedded up migration file.
type upMigration struct {
	version string
	stem    string
	name    string
	content string
}

// destructiveStatementRes are the statement classes the baseline up migration
// must not contain: each is a structural removal, an in-place conversion that
// can strand running readers/writers or destroy data, or a column-evolution
// step that would mean the baseline carries history instead of the final
// shape. Out-of-line `ALTER TABLE ONLY ... ADD CONSTRAINT` (pg_dump style) and
// `ALTER COLUMN ... SET DEFAULT` (final defaults) are final-shape statements
// and stay outside this list.
//
// Backfill UPDATE stays allowed — the baseline's UPDATE hits are all trigger
// `BEFORE UPDATE ON` clauses; DELETE/TRUNCATE (unbounded removal) do not.
var destructiveStatementRes = []struct {
	label string
	re    *regexp.Regexp
}{
	{"DROP <object>", regexp.MustCompile(`(?i)\bDROP\s+(TABLE|SCHEMA|COLUMN|INDEX|CONSTRAINT|POLICY|VIEW|MATERIALIZED|SEQUENCE|TYPE|FUNCTION|TRIGGER|DOMAIN|DEFAULT|DATABASE|ROLE)\b`)},
	{"TRUNCATE", regexp.MustCompile(`(?i)\bTRUNCATE\b`)},
	{"DELETE FROM", regexp.MustCompile(`(?i)\bDELETE\s+FROM\b`)},
	{"ALTER COLUMN <col> TYPE", regexp.MustCompile(`(?i)\bALTER\s+COLUMN\s+\S+\s+TYPE\b`)},
	{"RENAME", regexp.MustCompile(`(?i)\bRENAME\s+(TO|COLUMN)\b`)},
	{"SET NOT NULL", regexp.MustCompile(`(?i)\bSET\s+NOT\s+NULL\b`)},
	{"DROP CONSTRAINT", regexp.MustCompile(`(?i)\bDROP\s+CONSTRAINT\b`)},
	{"ADD COLUMN (evolution step)", regexp.MustCompile(`(?i)\bADD\s+COLUMN\b`)},
}

// stripSQLLineComments removes full-line -- comments. Documentation prose must
// not trip the destructive scan; statement text (including trailing comments
// after live code) stays scanned, which keeps the detector conservative.
func stripSQLLineComments(sql string) string {
	var kept []string
	for _, line := range strings.Split(sql, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// destructiveStatements returns the destructive statement classes found in
// comment-stripped SQL, each reported as "label at line N" (N counts the
// original file's live lines after stripping; line numbers are diagnostics,
// not a contract).
func destructiveStatements(sql string) []string {
	stripped := stripSQLLineComments(sql)
	var hits []string
	for _, d := range destructiveStatementRes {
		for _, loc := range d.re.FindAllStringIndex(stripped, -1) {
			hits = append(hits, fmt.Sprintf("%s at line %d",
				d.label, 1+strings.Count(stripped[:loc[0]], "\n")))
		}
	}
	return hits
}

// scanEmbeddedUpMigrations walks the embedded migrations and returns the up
// files sorted by version. The embedded set is byte-synced with
// ../../migrations by TestEmbeddedMigrationsInSyncWithRoot, so scanning the
// embed is scanning the canonical directory.
func scanEmbeddedUpMigrations(t *testing.T) []upMigration {
	t.Helper()
	var ups []upMigration
	err := fs.WalkDir(migrationsFS, "migrations", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		m := migrationFileNameRe.FindStringSubmatch(d.Name())
		if m == nil || m[3] != "up" {
			return nil
		}
		data, err := fs.ReadFile(migrationsFS, path)
		if err != nil {
			return err
		}
		ups = append(ups, upMigration{version: m[1], stem: m[2], name: d.Name(), content: string(data)})
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded migrations: %v", err)
	}
	sort.Slice(ups, func(i, j int) bool { return ups[i].version < ups[j].version })
	return ups
}

// TestBaselineUpIsFinalShape — the squashed set ships exactly one pair, and
// its up migration carries the final clean DDL only: none of the destructive
// or evolution statement classes an incremental migration could carry. The
// enforcement domain of the retired expand-contract guard (versions 0002..45)
// is now empty; what remains is the invariant over the baseline itself.
func TestBaselineUpIsFinalShape(t *testing.T) {
	ups := scanEmbeddedUpMigrations(t)
	if len(ups) != 1 {
		t.Fatalf("the squashed set must ship exactly one up migration (0001_init), got %d: %v",
			len(ups), ups)
	}
	base := ups[0]
	if base.version != "0001" || base.stem != "init" {
		t.Fatalf("the single up migration must be the 0001_init baseline, got %s", base.name)
	}
	if hits := destructiveStatements(base.content); len(hits) > 0 {
		t.Fatalf("the baseline up migration must carry the final shape only — no destructive or "+
			"evolution statements (direct CREATE/INSERT in dependency order):\n  - %s",
			strings.Join(hits, "\n  - "))
	}
}

// TestBaselineFinalShapeDetectorCatchesViolationClasses — sensitivity arm so
// the final-shape guard cannot pass vacuously (same pattern as
// TestDownSideDetectorCatchesRestorationClasses): every destructive/evolution
// class is driven with synthetic SQL and must be flagged with its diagnosis
// and a line number; the clean baseline shapes must pass, and full-line
// comment prose must not trip the scan.
func TestBaselineFinalShapeDetectorCatchesViolationClasses(t *testing.T) {
	// Clean final-shape statements, including the out-of-line forms the
	// baseline legitimately carries: they must never be flagged.
	clean := []string{
		"CREATE TABLE public.organizations (id uuid PRIMARY KEY, name text NOT NULL);",
		"ALTER TABLE ONLY public.guard_pack_state\n    ADD CONSTRAINT guard_pack_active_pin UNIQUE (active_version);",
		"ALTER TABLE ONLY public.models_registry ALTER COLUMN id SET DEFAULT nextval('public.models_registry_id_seq'::regclass);",
		"CREATE UNIQUE INDEX ux_dimensional_components_csv_identity ON public.dimensional_components (tenant_id);",
	}
	for _, sql := range clean {
		if hits := destructiveStatements(sql); len(hits) != 0 {
			t.Fatalf("clean final-shape statement must pass, got hits %v for: %s", hits, sql)
		}
	}

	classes := []struct {
		diagnosis string
		sql       string
		want      string
	}{
		{
			"DROP COLUMN destroying a final-shape column",
			"ALTER TABLE public.t DROP COLUMN x;",
			"DROP <object>",
		},
		{
			"DROP TABLE destroying a final-shape table",
			"DROP TABLE public.t;",
			"DROP <object>",
		},
		{
			"TRUNCATE removing rows",
			"TRUNCATE public.t;",
			"TRUNCATE",
		},
		{
			"DELETE FROM removing rows",
			"DELETE FROM public.t WHERE x = 1;",
			"DELETE FROM",
		},
		{
			"column type conversion",
			"ALTER TABLE public.t ALTER COLUMN x TYPE bigint;",
			"ALTER COLUMN <col> TYPE",
		},
		{
			"RENAME",
			"ALTER TABLE public.t RENAME TO t2;",
			"RENAME",
		},
		{
			"SET NOT NULL tightening in place",
			"ALTER TABLE public.t ALTER COLUMN x SET NOT NULL;",
			"SET NOT NULL",
		},
		{
			"DROP CONSTRAINT",
			"ALTER TABLE public.t DROP CONSTRAINT some_check;",
			"DROP CONSTRAINT",
		},
		{
			"ADD COLUMN evolution step",
			"ALTER TABLE public.t ADD COLUMN later_field text;",
			"ADD COLUMN (evolution step)",
		},
	}
	for _, tc := range classes {
		hits := destructiveStatements(tc.sql)
		if len(hits) == 0 {
			t.Fatalf("detector missed the violation class %q", tc.diagnosis)
		}
		joined := strings.Join(hits, "; ")
		if !strings.Contains(joined, tc.want) {
			t.Fatalf("violation class %q: want diagnosis containing %q, got %v",
				tc.diagnosis, tc.want, hits)
		}
		if !strings.Contains(joined, "at line ") {
			t.Fatalf("violation class %q: diagnosis must carry a line number, got %v",
				tc.diagnosis, hits)
		}
	}

	// Comment prose must not trip the destructive scan: documentation wording
	// above live statements stays documentation.
	prose := "-- the retired 0035 expand created this table; the baseline keeps its final shape\n" +
		"-- (a later contract migration would have dropped the superseded column)\n" +
		"CREATE TABLE public.final_shape (id integer);\n"
	if hits := destructiveStatements(prose); len(hits) != 0 {
		t.Fatalf("full-line comment prose must not trip the destructive scan, got: %v", hits)
	}
}
