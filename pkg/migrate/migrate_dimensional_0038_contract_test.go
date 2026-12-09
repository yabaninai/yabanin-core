package migrate

import (
	"os"
	"strings"
	"testing"
)

func TestDimensionalCSVIdentityMigrationContract(t *testing.T) {
	up, err := os.ReadFile("migrations/0038_dimensional_csv_identity.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("migrations/0038_dimensional_csv_identity.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	upSQL, downSQL := string(up), string(down)
	if got := strings.Count(upSQL, "ADD CONSTRAINT dimensional_components_csv_external_id_check"); got != 1 {
		t.Fatalf("up migration must install exactly one CSV-only constraint, got %d", got)
	}
	for _, fragment := range []string{
		"ADD COLUMN csv_external_id text",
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
			t.Errorf("up migration is missing contract fragment %q", fragment)
		}
	}
	if strings.Contains(upSQL, "NOT VALID") || strings.Contains(upSQL, "VALIDATE CONSTRAINT") {
		t.Fatal("adding the CSV-only constraint must not validate or reject legacy/JSON rows")
	}
	if strings.Contains(upSQL, "GRANT ") || strings.Contains(upSQL, "REVOKE ") {
		t.Fatal("CSV identity migration must not broaden database grants")
	}
	assertDimensionalCSVIdentityRollback(t, downSQL)
}

func assertDimensionalCSVIdentityRollback(t *testing.T, downSQL string) {
	t.Helper()
	lock := strings.Index(downSQL, "LOCK TABLE public.dimensional_components IN ACCESS EXCLUSIVE MODE;")
	rowSecurity := strings.Index(downSQL, "SET LOCAL row_security = off;")
	guard := strings.Index(downSQL, "IF EXISTS (")
	drop := strings.Index(downSQL, "DROP INDEX")
	if lock < 0 || rowSecurity < 0 || guard < 0 || drop < 0 || lock > rowSecurity || rowSecurity > guard || guard > drop || !strings.Contains(downSQL, "WHERE csv_external_id IS NOT NULL") {
		t.Fatal("down migration must lock, fail closed under RLS, and reject populated CSV identities before removing schema")
	}
}
