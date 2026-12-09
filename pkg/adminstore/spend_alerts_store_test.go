package adminstore

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestUpdateOrgSpendAlertSettingsRowsAffected(t *testing.T) {
	ctx := context.Background()
	threshold := 12.5
	webhook := "https://alerts.example.test/hook"

	t.Run("missing organization", func(t *testing.T) {
		calls := 0
		store := newForTest(&mockDB{
			execFn: func(_ context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
				calls++
				require.Contains(t, sql, "WHERE id = $1")
				require.Equal(t, []interface{}{"missing-org", &threshold, &webhook}, args)
				return pgconn.NewCommandTag("UPDATE 0"), nil
			},
		}, newTestLogger(), nil)

		err := store.UpdateOrgSpendAlertSettings(ctx, "missing-org", &threshold, &webhook)
		require.ErrorIs(t, err, ErrNotFound)
		require.ErrorIs(t, err, pgx.ErrNoRows)
		require.Equal(t, 1, calls, "only the scoped update was attempted")
	})

	t.Run("updated row", func(t *testing.T) {
		calls := 0
		store := newForTest(&mockDB{
			execFn: func(_ context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
				calls++
				require.Contains(t, sql, "WHERE id = $1")
				require.Equal(t, []interface{}{"existing-org", &threshold, &webhook}, args)
				return pgconn.NewCommandTag("UPDATE 1"), nil
			},
		}, newTestLogger(), nil)

		require.NoError(t, store.UpdateOrgSpendAlertSettings(ctx, "existing-org", &threshold, &webhook))
		require.Equal(t, 1, calls, "one scoped update was executed")
	})

	t.Run("execution failure", func(t *testing.T) {
		dbFailure := errors.New("injected database failure")
		calls := 0
		store := newForTest(&mockDB{
			execFn: func(_ context.Context, _ string, _ ...interface{}) (pgconn.CommandTag, error) {
				calls++
				return pgconn.CommandTag{}, dbFailure
			},
		}, newTestLogger(), nil)

		err := store.UpdateOrgSpendAlertSettings(ctx, "org-1", &threshold, &webhook)
		require.ErrorIs(t, err, dbFailure)
		require.NotErrorIs(t, err, ErrNotFound)
		require.NotErrorIs(t, err, pgx.ErrNoRows)
		require.Contains(t, err.Error(), "update org spend alert settings")
		require.Equal(t, 1, calls)
	})

	t.Run("nil database", func(t *testing.T) {
		store := newForTest(nil, newTestLogger(), nil)
		require.Error(t, store.UpdateOrgSpendAlertSettings(ctx, "org-1", &threshold, &webhook))
	})
}
