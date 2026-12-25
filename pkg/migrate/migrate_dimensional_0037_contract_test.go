package migrate

import (
	"strings"
	"testing"
)

// TestDimensionalMetersSQLContract — the shipped SQL text of the
// dimensional_meters final shape (embedded baseline, byte-synced with
// migrations/ by TestEmbeddedMigrationsInSyncWithRoot), not PostgreSQL
// behavior or privileges.
func TestDimensionalMetersSQLContract(t *testing.T) {
	up, err := migrationsFS.ReadFile("migrations/0001_init.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	upSQL := string(up)
	for _, clause := range []string{
		"CREATE TABLE public.dimensional_meters (",
		"CONSTRAINT dimensional_meters_org_id_fkey FOREIGN KEY (org_id)",
		"REFERENCES public.organizations (id) ON DELETE CASCADE",
		"CONSTRAINT dimensional_meters_boundary_check",
		"CHECK (boundary = ANY (ARRAY['measurement'::text, 'allocation'::text]))",
		"CONSTRAINT dimensional_meters_version_check",
		"CHECK (version > 0)",
		"ALTER TABLE public.dimensional_meters ENABLE ROW LEVEL SECURITY;",
		"ALTER TABLE public.dimensional_meters FORCE ROW LEVEL SECURITY;",
		"CREATE POLICY org_isolation ON public.dimensional_meters",
		"USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))",
		"WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))",
	} {
		if !strings.Contains(upSQL, clause) {
			t.Errorf("baseline up is missing the dimensional_meters fragment %q", clause)
		}
	}
	down, err := migrationsFS.ReadFile("migrations/0001_init.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(down), "DROP TABLE IF EXISTS public.dimensional_meters CASCADE;") {
		t.Fatal("the baseline down must drop dimensional_meters (structural reverse)")
	}
}
