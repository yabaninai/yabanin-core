package migrate

import (
	"os"
	"strings"
	"testing"
)

// This checks the shipped SQL text, not PostgreSQL behavior or privileges.
func TestDimensionalMetersSQLContract(t *testing.T) {
	up, err := os.ReadFile("migrations/0037_dimensional_meters.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, clause := range []string{
		"PRIMARY KEY (org_id, meter, version)",
		"REFERENCES public.organizations (id) ON DELETE CASCADE",
		"CHECK (version > 0)",
		"CHECK (boundary = ANY (ARRAY['measurement'::text, 'allocation'::text]))",
		"ALTER TABLE public.dimensional_meters ENABLE ROW LEVEL SECURITY;",
		"ALTER TABLE public.dimensional_meters FORCE ROW LEVEL SECURITY;",
		"USING ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))",
		"WITH CHECK ((org_id = (NULLIF(current_setting('app.current_org'::text, true), ''::text))::uuid))",
	} {
		if !strings.Contains(string(up), clause) {
			t.Errorf("0037 up missing %q", clause)
		}
	}
	down, err := os.ReadFile("migrations/0037_dimensional_meters.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	var statements []string
	for _, line := range strings.Split(string(down), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "--") {
			statements = append(statements, line)
		}
	}
	if strings.Join(statements, " ") != "DROP TABLE IF EXISTS public.dimensional_meters;" {
		t.Fatalf("unexpected 0037 down statements: %q", statements)
	}
}
