package migrate

import (
	"strings"
	"testing"
)

// TestDimensionalCSVIdentityMigrationContract — the shipped SQL text of the
// CSV identity final shape (embedded baseline, byte-synced with migrations/
// by TestEmbeddedMigrationsInSyncWithRoot), not PostgreSQL behavior or
// privileges.
func TestDimensionalCSVIdentityMigrationContract(t *testing.T) {
	up, err := migrationsFS.ReadFile("migrations/0001_init.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	upSQL := string(up)
	if got := strings.Count(upSQL, "ADD CONSTRAINT dimensional_components_csv_external_id_check"); got != 1 {
		t.Fatalf("the baseline must install exactly one CSV-only constraint, got %d", got)
	}
	for _, fragment := range []string{
		"csv_external_id text",
		"csv_external_id IS NULL OR",
		"octet_length(tenant_id) BETWEEN 1 AND 128",
		"octet_length(meter) BETWEEN 1 AND 128",
		"octet_length(source_kind) BETWEEN 1 AND 128",
		"octet_length(source_ref) BETWEEN 1 AND 128",
		"octet_length(csv_external_id) BETWEEN 1 AND 128",
		"CREATE UNIQUE INDEX ux_dimensional_components_csv_identity",
		"(org_id, tenant_id, meter, source_kind, source_ref, csv_external_id)",
		"WHERE csv_external_id IS NOT NULL",
	} {
		if !strings.Contains(upSQL, fragment) {
			t.Errorf("baseline up is missing the CSV identity fragment %q", fragment)
		}
	}
	// No evolution staging, no privilege drift: the baseline ships final
	// shapes only and must not touch the grant surface.
	for _, banned := range []struct{ fragment, why string }{
		{"NOT VALID", "the CSV-only constraint must not validate or reject legacy/JSON rows"},
		{"VALIDATE CONSTRAINT", "the CSV-only constraint must not validate or reject legacy/JSON rows"},
		{"GRANT ", "the baseline must not broaden database grants"},
		{"REVOKE ", "the baseline must not broaden database grants"},
	} {
		if strings.Contains(upSQL, banned.fragment) {
			t.Fatal(banned.why)
		}
	}
	down, err := migrationsFS.ReadFile("migrations/0001_init.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(down), "DROP TABLE IF EXISTS public.dimensional_components CASCADE;") {
		t.Fatal("the baseline down must drop dimensional_components (structural reverse)")
	}
}
