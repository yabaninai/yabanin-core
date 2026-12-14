package historyops

// Integration coverage on a real PostgreSQL stand: the statements the
// archive-remove tests use to read ids back return bigint ids in numeric
// order across a digit boundary.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestFlakeProbeOwnerSQL_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, _ := seedPlanOrderOrg(t)
	ctx := context.Background()
	for _, fx := range []planOrderFixture{planOrderCalls, planOrderInvocations} {
		rows, err := pool.Query(ctx, fmt.Sprintf(flakeProbeOwnerSQL, fx.table), planOrderIDs)
		require.NoError(t, err)
		require.Equal(t, planOrderIDTexts, firstColumnTexts(t, rows), fx.table)
	}
}

func TestFlakeProbeOrgScanSQL_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, orgID := seedPlanOrderOrg(t)
	ctx := context.Background()
	for _, fx := range []planOrderFixture{planOrderCalls, planOrderInvocations} {
		rows, err := pool.Query(ctx, fmt.Sprintf(flakeProbeOrgScanSQL, fx.table), orgID)
		require.NoError(t, err)
		require.Equal(t, planOrderIDTexts, firstColumnTexts(t, rows), fx.table)
	}
}

func TestMessageCaptureSQL_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, sessionID := seedQueryOrderMessages(t)
	rows, err := pool.Query(context.Background(), messageCaptureSQL, sessionID)
	require.NoError(t, err)
	require.Equal(t, planOrderIDTexts, firstColumnTexts(t, rows))
}

// seedQueryOrderMessages seeds one org with one session that holds one
// message per id of planOrderIDs and removes the messages when the test
// ends. Like seedPlanOrderOrg it inserts in reverse numeric order, so only a
// sort yields an expected order.
func seedQueryOrderMessages(t *testing.T) (testPGPool, string) {
	t.Helper()
	pool := testdb.Postgres(t)
	ctx := context.Background()
	orgID := seedPreviewOrg(t, ctx, pool)
	at := time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC)
	sessionID := insertSession(t, ctx, pool, orgID, at)
	t.Cleanup(func() {
		_, err := pool.Exec(ctx, "DELETE FROM messages WHERE session_id = $1::uuid AND id = ANY($2::bigint[])",
			sessionID, planOrderIDs)
		require.NoError(t, err)
	})
	for i := len(planOrderIDs) - 1; i >= 0; i-- {
		_, err := pool.Exec(ctx, `INSERT INTO messages (id, session_id, role, content, home_region, created_at)
		  VALUES ($1, $2::uuid, 'user', 'order', 'sg', $3)`, planOrderIDs[i], sessionID, at)
		require.NoError(t, err)
	}
	return pool, sessionID
}

// firstColumnTexts reads the text of the first column of every row and
// closes the rows.
func firstColumnTexts(t *testing.T, rows pgx.Rows) []string {
	t.Helper()
	defer rows.Close()
	var texts []string
	for rows.Next() {
		values, err := rows.Values()
		require.NoError(t, err)
		text, ok := values[0].(string)
		require.True(t, ok, "first column is text, got %T", values[0])
		texts = append(texts, text)
	}
	require.NoError(t, rows.Err())
	return texts
}
