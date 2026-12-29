package adminstore

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

const reportOwnerFixture = "22222222-2222-2222-2222-222222222222"

func singleReportSnapshot(t *testing.T, tx *policyTxDouble) *Store {
	t.Helper()
	begins := 0
	db := &mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		begins++
		require.Equal(t, 1, begins, "authorization and reporting must not begin separate transactions")
		return tx, nil
	}}
	t.Cleanup(func() { require.Equal(t, 1, begins) })
	return newForTest(db, newTestLogger(), nil)
}

func requireReportSnapshotStarted(t *testing.T, tx *policyTxDouble) {
	t.Helper()
	require.GreaterOrEqual(t, len(tx.execs), 2)
	require.Equal(t, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ", tx.execs[0].sql)
	require.Equal(t, "SELECT set_config('app.current_org', $1, true)", tx.execs[1].sql)
	require.Equal(t, []any{dimensionalTestOrg}, tx.execs[1].args)
	require.False(t, tx.committed)
}

func TestSavedDimensionalReportReadsLiteralQuantityFromStoredScope(t *testing.T) {
	quantity := "12.340001"
	row := dimensionalFakeRow(&quantity, nil, nil, dimensions.PrecisionEstimated, dimensions.LifecycleProvisional, "", nil, nil)
	row[0], row[3], row[5], row[6] = dimensionalTestOrg, "same-request", "energy.grid", "Wh"
	queries := 0
	tx := &policyTxDouble{}
	*tx = policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			requireReportSnapshotStarted(t, tx)
			queries++
			switch queries {
			case 1:
				require.Contains(t, sql, "JOIN admin_org_memberships")
				require.Equal(t, []any{dimensionalTestOrg, reportOwnerFixture}, args)
				return reportAccessRow{role: RoleReader}
			case 2:
				require.Contains(t, sql, "WHERE org_id = $1::uuid AND owner_id = $2::uuid")
				require.Equal(t, []any{dimensionalTestOrg, reportOwnerFixture}, args)
				return &meterLatestRow{row: []any{1, "same-request", "2026-11-24T00:00:00.000000001Z", "2026-11-25T00:00:00Z"}}
			default:
				require.Equal(t, []any{dimensionalTestOrg, dimensionalTestOrg, "same-request", int64(1795478400), int32(1), int64(1795564800), int32(0)},
					args, "the report preset window binds the int64 seconds the leakproof carrier compare seeks")
				return &mockPGXRow{data: [][]interface{}{{int64(1)}}}
			}
		},
		queryFn: func(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
			requireReportSnapshotStarted(t, tx)
			require.Equal(t, 3, queries)
			require.Equal(t, []any{50, 0}, args[len(args)-2:])
			return &dimensionalRowsFake{rows: [][]any{row}}, nil
		},
	}
	store := singleReportSnapshot(t, tx)
	rows, total, query, err := store.RunDimensionalReport(t.Context(), dimensionalTestOrg, reportOwnerFixture, 1)
	require.NoError(t, err)
	require.True(t, tx.committed)
	require.EqualValues(t, 1, total)
	require.Equal(t, "2026-11-24 00:00:00.000000001 +0000 UTC", query.From.String())
	require.Len(t, rows, 1)
	require.Equal(t, []any{"same-request", "energy.grid", "Wh", "12.340001", dimensions.PrecisionEstimated, "provider-report"},
		[]any{rows[0].RequestID, rows[0].Meter, rows[0].Unit, rows[0].Quantity.String(), rows[0].Precision, rows[0].Method})
}

func TestSavedDimensionalReportCanonicalScope(t *testing.T) {
	report, err := CanonicalDimensionalReport(DimensionalReportPreset{
		RequestID: "same-request", From: "2026-12-01T01:00:00.000000001+01:00", To: "2026-12-02T00:00:00Z",
	})
	require.NoError(t, err)
	require.Equal(t, DimensionalReportPreset{
		RequestID: "same-request", From: "2026-12-01T00:00:00.000000001Z", To: "2026-12-02T00:00:00Z",
	}, report)
}

func TestSavedDimensionalReportUnboundedScopesRefused(t *testing.T) {
	const start = "2026-12-01T00:00:00Z"
	for _, tc := range []struct {
		name string
		body DimensionalReportPreset
	}{
		{"missing request", DimensionalReportPreset{From: start, To: "2026-12-02T00:00:00Z"}},
		{"missing end", DimensionalReportPreset{RequestID: "same-request", From: start}},
		{"empty window", DimensionalReportPreset{RequestID: "same-request", From: start, To: start}},
		{"too long", DimensionalReportPreset{RequestID: "same-request", From: start, To: "2027-01-01T00:00:00.000000001Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CanonicalDimensionalReport(tc.body)
			require.Error(t, err)
		})
	}
}

func TestSavedDimensionalReportDenialStopsBeforeDefinitionAndObservations(t *testing.T) {
	unavailable := errors.New("membership unavailable")
	for _, tc := range []struct {
		name string
		role OrgRole
		err  error
		want error
	}{
		{"revoked or demoted to nonmember", "", nil, ErrNotFound},
		{"inactive or missing", "", pgx.ErrNoRows, pgx.ErrNoRows},
		{"downgraded", RolePartner, nil, ErrNotFound},
		{"lookup failure", "", unavailable, unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads []string
			tx := &policyTxDouble{}
			*tx = policyTxDouble{
				queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
					requireReportSnapshotStarted(t, tx)
					reads = append(reads, sql)
					require.Equal(t, []any{dimensionalTestOrg, reportOwnerFixture}, args)
					return reportAccessRow{role: tc.role, err: tc.err}
				},
				queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
					t.Fatal("denied request entered the observation reader")
					return nil, errors.New("unreachable: denied authorization must stop before the observation read")
				},
			}
			store := singleReportSnapshot(t, tx)
			rows, total, query, err := store.RunDimensionalReport(t.Context(), dimensionalTestOrg, reportOwnerFixture, 1)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, rows)
			require.Zero(t, total)
			require.Zero(t, query)
			require.Len(t, reads, 1)
			require.False(t, tx.committed)
			require.True(t, tx.rolledBack)
			require.Contains(t, reads[0], "JOIN admin_org_memberships")
		})
	}
}

type reportAccessRow struct {
	root bool
	role OrgRole
	err  error
}

func TestSavedDimensionalReportMalformedStorageStopsBeforeObservationRead(t *testing.T) {
	const from = "2026-12-02T00:00:00Z"
	for _, to := range []string{"2026-12-01T00:00:00Z", "2027-01-02T00:00:00.000000001Z", "2026-12-02t00:00:00z"} {
		t.Run(to, func(t *testing.T) {
			queries := 0
			tx := &policyTxDouble{
				queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
					queries++
					switch queries {
					case 1:
						return reportAccessRow{root: true}
					case 2:
						return &meterLatestRow{row: []any{1, "same-request", from, to}}
					default:
						t.Fatalf("invalid definition reached query: %s", sql)
						return nil
					}
				},
				queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
					t.Fatal("invalid definition reached observation page")
					return nil, errors.New("unreachable: invalid stored report must stop before the observation read")
				},
			}
			store := singleReportSnapshot(t, tx)
			rows, total, scope, err := store.RunDimensionalReport(t.Context(), dimensionalTestOrg, reportOwnerFixture, 1)
			require.ErrorIs(t, err, ErrInvalidStoredDimensionalReport)
			require.Equal(t, 2, queries)
			require.Empty(t, rows)
			require.Zero(t, total)
			require.Zero(t, scope)
		})
	}
}

func (r reportAccessRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*bool) = r.root
	*dest[1].(*string) = string(r.role)
	return nil
}
