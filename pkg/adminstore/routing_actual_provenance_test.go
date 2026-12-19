package adminstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestGetActualRouting_ObservedPairsAndCoverage(t *testing.T) {
	from := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	db := &mockDB{queryFn: func(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
		require.Equal(t, []any{"org-a", from, to}, args)
		return &mockPGXRows{data: [][]any{
			{"", "served-a", int64(1)},
			{"requested", "served-a", int64(1)},
			{"requested", "served-b", int64(1)},
		}}, nil
	}}
	store := newForTest(db, newTestLogger(), nil)
	got, err := store.GetActualRouting(t.Context(), "org-a", from, to)
	require.NoError(t, err)
	require.Equal(t, &RoutingActual{
		Edges: []RoutingActualEdge{
			{From: "requested", To: "served-a", Requests: 1, Share: 0.5},
			{From: "requested", To: "served-b", Requests: 1, Share: 0.5},
		},
		Coverage: RoutingActualCoverage{
			TotalRequests: 3, AttributedRequests: 2, UnattributedRequests: 1, Share: 2.0 / 3.0,
		},
	}, got)
}
