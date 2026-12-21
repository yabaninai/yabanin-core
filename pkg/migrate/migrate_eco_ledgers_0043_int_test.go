//go:build integration

package migrate

// 0043_eco_units_carbon_credits lifecycle audit on a disposable database
// (Docker/testcontainers, same gate as TestRun_UpDownUpCycle):
//   - the up adds the eco unit and certificate tables with their FORCE RLS
//     posture and named organization foreign keys,
//   - a constrained login sees each ledger's rows only inside its
//     organization, and moves a certificate only there,
//   - the immutability and no-delete triggers hold for ordinary writers,
//   - the down to 0042 removes both and keeps every component quantity,
//   - the re-upgrade restores empty structure.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// ledgerCycleRetire is the lifecycle UPDATE the store issues for a
// retirement, spelled here so the probe runs exactly that statement.
const ledgerCycleRetire = `UPDATE carbon_credit_certificates SET status = $4, retirement_evidence_digest = $5, retired_at = $6 WHERE org_id = $1 AND registry_id = $2 AND serial = $3 AND status = $7`

// TestRun_EcoLedgersUpDownReupgrade runs the 0043 cycle against a fresh
// container.
func TestRun_EcoLedgersUpDownReupgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "docker/testcontainers must be available for the 0043 cycle audit")
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	connStr := dimensional0038Connection(t, ctx, container)
	p := mustPool(t, connStr)
	waitForDBReady(t, ctx, p)

	up1, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "initial upgrade should apply the full schema")
	require.EqualValues(t, 43, up1.Version, "the fresh install must land at the current head")
	for _, table := range []string{"eco_units", "carbon_credit_certificates"} {
		requireTableExists(t, connStr, table)
		requireLedgerTableScoped(t, ctx, p, table)
	}

	seedDimensionalAndMoneyRow(t, ctx, p)
	var orgID string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT org_id::text FROM dimensional_components WHERE component_id = 'comp-cycle'`).Scan(&orgID))
	_, err = p.Exec(ctx, `INSERT INTO eco_units (org_id, unit, version, co2e_unit, co2e_quantity_text, per_text, factor_id, factor_version, uncertainty_class)
		VALUES ($1::uuid, 'eco.credit', 1, 'gCO2e', '276', '1000', 'grid.eu', 1, 'modeled')`, orgID)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `INSERT INTO carbon_credit_certificates (org_id, registry_id, serial, vintage, quantity_text, issued_at, status)
		VALUES ($1::uuid, 'vcs', 'VCS-001-2024', 2024, '1000', '2026-03-01T09:30:00Z', 'recorded')`, orgID)
	require.NoError(t, err)

	// Ordinary writers cannot rewrite a unit version or remove evidence.
	_, err = p.Exec(ctx, `UPDATE eco_units SET per_text = '500' WHERE org_id = $1::uuid`, orgID)
	require.ErrorContains(t, err, "immutable")
	_, err = p.Exec(ctx, `DELETE FROM carbon_credit_certificates WHERE org_id = $1::uuid`, orgID)
	require.ErrorContains(t, err, "never deleted")

	probe := ledgerRLSProbe(t, ctx, p, connStr)
	requireLedgerRowsScopedToOrganization(t, ctx, probe, orgID)
	requireCertificateRetirementScopedToOrganization(t, ctx, probe, orgID)

	// Down to 0042: both ledgers are gone, component quantities stay.
	down1, err := Down(ctx, connStr, "sg", 42)
	require.NoError(t, err, "downgrade to 0042 should succeed")
	require.EqualValues(t, 42, down1.Version)
	requireTableMissing(t, ctx, p, "eco_units", "the 0043 down must drop the unit ledger")
	requireTableMissing(t, ctx, p, "carbon_credit_certificates", "the 0043 down must drop the certificate ledger")
	var quantity string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT quantity_text FROM dimensional_components WHERE component_id = 'comp-cycle'`).Scan(&quantity))
	require.Equal(t, "0.02", quantity, "a downgrade must keep component quantities")

	up2, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "re-upgrade should succeed")
	require.EqualValues(t, 43, up2.Version)
	for table, count := range map[string]string{
		"eco_units":                  `SELECT count(*) FROM eco_units`,
		"carbon_credit_certificates": `SELECT count(*) FROM carbon_credit_certificates`,
	} {
		requireTableExists(t, connStr, table)
		var rows int64
		require.NoError(t, p.QueryRow(ctx, count).Scan(&rows))
		require.Zero(t, rows, table+": a down never restores data")
	}
}

// requireLedgerTableScoped pins one ledger table's posture: FORCE row
// security and the organization foreign key named like its siblings'.
func requireLedgerTableScoped(t *testing.T, ctx context.Context, p *pgxpool.Pool, table string) {
	t.Helper()
	var rowLevel, forced bool
	require.NoError(t, p.QueryRow(ctx, `SELECT c.relrowsecurity, c.relforcerowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relname = $1`, table).
		Scan(&rowLevel, &forced))
	require.True(t, rowLevel && forced, "%s rows are isolated by organization even for the table owner", table)
	var n int
	require.NoError(t, p.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname = $1 AND conrelid = $2::regclass`, table+"_org_id_fkey", "public."+table).Scan(&n))
	require.Equal(t, 1, n, "the %s organization foreign key is named", table)
}

// ledgerRLSProbe opens ledger_probe, a non-superuser login without
// BYPASSRLS that may read both ledgers and move certificates, and retires
// it with the test.
func ledgerRLSProbe(t *testing.T, ctx context.Context, p *pgxpool.Pool, connStr string) *pgxpool.Pool {
	t.Helper()
	_, err := p.Exec(ctx, `DO $$ BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'ledger_probe') THEN
		CREATE ROLE ledger_probe LOGIN PASSWORD 'probe';
	END IF; END $$`)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `GRANT USAGE ON SCHEMA public TO ledger_probe;
	GRANT SELECT ON public.eco_units TO ledger_probe;
	GRANT SELECT, UPDATE ON public.carbon_credit_certificates TO ledger_probe`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = p.Exec(context.Background(),
			`REVOKE ALL ON public.eco_units FROM ledger_probe;
			 REVOKE ALL ON public.carbon_credit_certificates FROM ledger_probe;
			 REVOKE USAGE ON SCHEMA public FROM ledger_probe;
			 DROP ROLE IF EXISTS ledger_probe`)
	})
	return mustPool(t, strings.Replace(connStr, "postgres:postgres", "ledger_probe:probe", 1))
}

// requireLedgerRowsScopedToOrganization reads each ledger as the probe:
// nothing outside the organization GUC, exactly the organization's row
// inside it.
func requireLedgerRowsScopedToOrganization(t *testing.T, ctx context.Context, probe *pgxpool.Pool, orgID string) {
	t.Helper()
	counts := map[string]string{
		"eco_units":                  `SELECT count(*) FROM eco_units`,
		"carbon_credit_certificates": `SELECT count(*) FROM carbon_credit_certificates`,
	}
	for table, count := range counts {
		var outside int
		require.NoError(t, probe.QueryRow(ctx, count).Scan(&outside))
		require.Zero(t, outside, table+": without the organization GUC the policy discloses nothing")
		tx, err := probe.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", orgID)
		require.NoError(t, err)
		var inside int
		require.NoError(t, tx.QueryRow(ctx, count).Scan(&inside))
		require.Equal(t, 1, inside, table+": inside the organization the row is readable")
		require.NoError(t, tx.Rollback(ctx))
	}
}

// requireCertificateRetirementScopedToOrganization runs the store's
// retirement as the probe: inside the organization it reaches exactly the
// one recorded row, and under another organization the policy filters every
// row before the write — a silent zero, never a foreign retirement.
func requireCertificateRetirementScopedToOrganization(t *testing.T, ctx context.Context, probe *pgxpool.Pool, orgID string) {
	t.Helper()
	retire := func(scope string) int64 {
		tx, err := probe.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", scope)
		require.NoError(t, err)
		tag, err := tx.Exec(ctx, ledgerCycleRetire, orgID, "vcs", "VCS-001-2024", "retired",
			strings.Repeat("a", 64), time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC), "recorded")
		require.NoError(t, err, "the retirement itself is admitted under row security")
		return tag.RowsAffected()
	}
	require.EqualValues(t, 1, retire(orgID), "the organization retires its own certificate")
	require.Zero(t, retire("00000000-0000-4000-8000-000000000000"), "another organization retires nothing")
}
