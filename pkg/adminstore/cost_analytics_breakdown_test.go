package adminstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type breakdownScanFailure struct{ *mockPGXRows }

func (r *breakdownScanFailure) Scan(...interface{}) error { return errors.New("scan failure") }

func TestCostBreakdownErrorsDiscardPartialResults(t *testing.T) {
	for _, kind := range []string{"model", "day"} {
		for _, failure := range []string{"query", "scan", "iteration"} {
			t.Run(kind+"/"+failure, func(t *testing.T) {
				assertBreakdownFailure(t, kind, failure)
			})
		}
	}
}

func assertBreakdownFailure(t *testing.T, kind, failure string) {
	t.Helper()
	row := []interface{}{"model", float64(1), 1, int64(2), int64(3)}
	if kind == "day" {
		row = []interface{}{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), float64(1), 1}
	}
	store := newForTest(&mockDB{queryFn: func(context.Context, string, ...interface{}) (pgx.Rows, error) {
		rows := &mockPGXRows{data: [][]interface{}{row}}
		switch failure {
		case "query":
			return nil, errors.New("query failure")
		case "scan":
			return &breakdownScanFailure{rows}, nil
		default:
			rows.err = errors.New("iteration failure")
			return rows, nil
		}
	}}, newTestLogger(), nil)
	if kind == "model" {
		got, err := store.costByModel(context.Background(), "true", nil)
		require.ErrorContains(t, err, "cost analytics by-model "+failureLabel(failure))
		require.Nil(t, got)
	} else {
		got, err := store.costByDay(context.Background(), "true", nil)
		require.ErrorContains(t, err, "cost analytics by-day "+failureLabel(failure))
		require.Nil(t, got)
	}
}

func failureLabel(failure string) string {
	if failure == "iteration" {
		return "rows"
	}
	return failure
}
