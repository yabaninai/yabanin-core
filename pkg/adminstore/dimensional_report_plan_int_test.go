package adminstore

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestDimensionalReportIndexPlansPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	owner := openAdminTestPool(t)
	org, _ := dimensionalTestOrgs(t, context.WithoutCancel(t.Context()), owner)
	q := reportFixtureQuery(DimensionalByMeter)
	seedDimensionalPlanHistory(t, owner, org, q)
	app := New(testdb.PostgresApp(t, "eu"), slog.New(slog.DiscardHandler), nil)
	for _, tc := range []struct {
		name    string
		seconds int
		rows    int
		buffers int
	}{{"sparse", 2, 1, 64}, {"dense", 1025, 1004, 5000}} {
		t.Run(tc.name, func(t *testing.T) {
			q.To = q.From.Add(time.Duration(tc.seconds)*time.Second - time.Nanosecond)
			plan := explainDimensionalReport(t, app, org, q)
			require.Equal(t, tc.rows, plan.Rows)
			require.Contains(t, plan.indexes(), "idx_dimensional_report_window")
			require.Contains(t, plan.indexes(), "idx_dimensional_report_successor")
			require.Positive(t, plan.Hit+plan.Read)
			require.LessOrEqual(t, plan.Hit+plan.Read, tc.buffers)
		})
	}
	q.To = q.From.Add(12_000 * time.Second)
	q.Unit = "kWh"
	_, err := app.QueryDimensionalReport(t.Context(), org, q)
	require.ErrorContains(t, err, "more than 10000 observations in the meter window")
}

func seedDimensionalPlanHistory(t *testing.T, pool *pgxpool.Pool, org string, q DimensionalReportQuery) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO dimensional_components
(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text, source_kind, source_ref, method,
 event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle,
 corrects_event_id, corrects_component_id)
SELECT $1::uuid, $2, g::text, 'component', 'request', $3, 'Wh', '1', 'test', 'test', 'test',
 $4::bigint + g, 0, $4::bigint + g, 0, 'measurement', 'exact',
 CASE WHEN g % 50 = 0 THEN 'corrected' ELSE 'final' END,
 CASE WHEN g % 50 = 0 THEN (g - 1)::text ELSE NULL END,
 CASE WHEN g % 50 = 0 THEN 'component' ELSE '' END
FROM generate_series(-40000, 12000) g`, org, q.TenantID, q.Meter, q.From.Unix())
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `ANALYZE dimensional_components`)
	require.NoError(t, err)
}

type dimensionalExplainNode struct {
	Index string                   `json:"Index Name"`
	Hit   int                      `json:"Shared Hit Blocks"`
	Read  int                      `json:"Shared Read Blocks"`
	Rows  int                      `json:"Actual Rows"`
	Loops int                      `json:"Actual Loops"`
	Plans []dimensionalExplainNode `json:"Plans"`
}

func (n dimensionalExplainNode) indexes() []string {
	var names []string
	if n.Index != "" && n.Loops > 0 {
		names = append(names, n.Index)
	}
	for _, child := range n.Plans {
		names = append(names, child.indexes()...)
	}
	return names
}

func explainDimensionalReport(t *testing.T, store *Store, org string, q DimensionalReportQuery) dimensionalExplainNode {
	t.Helper()
	ctx := t.Context()
	var raw []byte
	err := store.withPolicyTx(ctx, org, func(tx auditTx) error {
		return tx.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+dimensionalReportSQL, dimensionalReportArgs(org, q)...).Scan(&raw)
	})
	require.NoError(t, err)
	var plans []struct{ Plan dimensionalExplainNode }
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	return plans[0].Plan
}
