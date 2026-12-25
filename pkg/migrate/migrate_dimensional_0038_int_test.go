//go:build integration

package migrate

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// dimensional CSV identity final-shape audit on a disposable database
// (Docker/testcontainers, same gate as the other dimensional audits): the
// squashed baseline installs the partial unique identity index and the
// CSV-only check, and ordinary writers observe exactly their scope —
//   - an exact tuple repeat inside one organization is rejected with
//     ux_dimensional_components_csv_identity,
//   - changing any indexed component (tenant, meter, source kind, source
//     reference, csv id) or moving to another organization admits the row,
//   - rows with a NULL csv_external_id (legacy/JSON-shaped observations) are
//     admitted in any number, never guessed into the identity.
//
// The 2026-12-25 squash folded the 0038 expansion into the 0001_init
// baseline, so the old down-to-0037 rollback-guard narrative has no target
// left: there is no intermediate version to roll back to, and the down side
// of the baseline is covered by the down-side packet.
func TestRun_DimensionalCSVIdentityUniqueScopeAndNullRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"), testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	connStr := dimensional0038Connection(t, ctx, container)
	p := mustPool(t, connStr)
	t.Cleanup(p.Close)
	waitForDBReady(t, ctx, p)
	requireCSVIdentityVersion(t, ctx, connStr)
	orgA := createCSVIdentityOrg(t, ctx, p, "csv-identity-a")
	orgB := createCSVIdentityOrg(t, ctx, p, "csv-identity-b")

	// The exact tuple repeat inside one organization is the one rejection.
	insertCSVIdentity(t, ctx, p, orgA, "tenant-a", "meter-a", "source-a", "ref-a", "id-1", "event-1", "component-1")
	insertCSVIdentityDuplicateError(t, ctx, p, orgA, "tenant-a", "meter-a", "source-a", "ref-a", "id-1", "event-2", "component-2")
	// Each indexed component changed in isolation admits the row.
	for i, tuple := range [][5]string{
		{"tenant-b", "meter-a", "source-a", "ref-a", "id-1"},
		{"tenant-a", "meter-b", "source-a", "ref-a", "id-1"},
		{"tenant-a", "meter-a", "source-b", "ref-a", "id-1"},
		{"tenant-a", "meter-a", "source-a", "ref-b", "id-1"},
	} {
		insertCSVIdentity(t, ctx, p, orgA, tuple[0], tuple[1], tuple[2], tuple[3], tuple[4], fmt.Sprintf("variation-%d", i), fmt.Sprintf("variation-component-%d", i))
	}
	// The identity scope is per organization.
	insertCSVIdentity(t, ctx, p, orgB, "tenant-a", "meter-a", "source-a", "ref-a", "id-1", "other-org-event", "other-org-component")
	// The csv id itself is part of the scope.
	insertCSVIdentity(t, ctx, p, orgA, "tenant-a", "meter-a", "source-a", "ref-a", "id-2", "different-id-event", "different-id-component")
	// NULL csv ids are legacy/JSON rows: admitted, in any number, never guessed.
	insertCSVIdentityNull(t, ctx, p, orgA, "legacy-event-1", "legacy-component-1")
	insertCSVIdentityNull(t, ctx, p, orgA, "legacy-event-2", "legacy-component-2")

	requireCSVIdentityCount(t, ctx, p, orgA, 8)
	requireCSVIdentityCount(t, ctx, p, orgB, 1)
}

func dimensional0038Connection(t *testing.T, ctx context.Context, container *testpostgres.PostgresContainer) string {
	t.Helper()
	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	parts := strings.Split(port.Port(), "/")
	return fmt.Sprintf("postgres://postgres:postgres@%s:%s/yabanin?sslmode=disable", host, parts[0])
}

func requireCSVIdentityVersion(t *testing.T, ctx context.Context, connStr string) {
	t.Helper()
	result, err := Run(ctx, connStr, "sg")
	require.NoError(t, err)
	require.EqualValues(t, jointScenario.headVersion, result.Version)
}

func createCSVIdentityOrg(t *testing.T, ctx context.Context, p *pgxpool.Pool, name string) string {
	t.Helper()
	var id string
	require.NoError(t, p.QueryRow(ctx,
		`INSERT INTO organizations (name, slug) VALUES ($1, $1) RETURNING id::text`, name).Scan(&id))
	return id
}

func insertCSVIdentity(t *testing.T, ctx context.Context, p *pgxpool.Pool, org, tenant, meter, kind, ref, external, event, component string) {
	t.Helper()
	_, err := p.Exec(ctx, csvIdentityInsertSQL, org, tenant, meter, kind, ref, external, event, component)
	require.NoError(t, err)
}

func insertCSVIdentityDuplicateError(t *testing.T, ctx context.Context, p *pgxpool.Pool, org, tenant, meter, kind, ref, external, event, component string) {
	t.Helper()
	_, err := p.Exec(ctx, csvIdentityInsertSQL, org, tenant, meter, kind, ref, external, event, component)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23505", pgErr.Code)
	require.Equal(t, "ux_dimensional_components_csv_identity", pgErr.ConstraintName)
}

func insertCSVIdentityNull(t *testing.T, ctx context.Context, p *pgxpool.Pool, org, event, component string) {
	t.Helper()
	_, err := p.Exec(ctx, `INSERT INTO public.dimensional_components
		(org_id, tenant_id, event_id, component_id, request_id, meter, unit, source_kind, source_ref,
		 method, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
		 boundary, precision_kind, lifecycle, csv_external_id)
		VALUES ($1::uuid, 'tenant-a', $2, $3, 'request', 'meter-a', 'unit', 'source-a', 'ref-a',
		 'method', 0, 0, 0, 0, 'measurement', 'exact', 'final', NULL)`, org, event, component)
	require.NoError(t, err)
}

func requireCSVIdentityCount(t *testing.T, ctx context.Context, p *pgxpool.Pool, org string, want int) {
	t.Helper()
	var count int
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM public.dimensional_components WHERE org_id = $1::uuid`, org).Scan(&count))
	require.Equal(t, want, count)
}

const csvIdentityInsertSQL = `INSERT INTO public.dimensional_components
	(org_id, tenant_id, event_id, component_id, request_id, meter, unit, source_kind, source_ref,
	 method, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
	 boundary, precision_kind, lifecycle, csv_external_id)
	VALUES ($1::uuid, $2, $7, $8, 'request', $3, 'unit', $4, $5,
	 'method', 0, 0, 0, 0, 'measurement', 'exact', 'final', $6)`
