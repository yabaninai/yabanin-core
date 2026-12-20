package consumer

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/credits"
	"github.com/stretchr/testify/require"
)

// A hop row committed before the pack service receipt existed names the
// endpoint without a receipt member; it must keep verifying against the wire.
func TestFactsRowBeforeReceiptStillVerifies(t *testing.T) {
	facts := chargedTerminalFacts()
	facts["endpoint"] = "pack_service"
	delete(facts, "pack_service")
	wire := make(map[string]interface{}, len(facts))
	for key, value := range facts {
		if s := value.(string); s != "" {
			wire[key] = s
		}
	}
	var mu sync.Mutex
	var intents, logs, transitions int
	db := &mockDB{
		QueryRowFn: admissionRow(1, &fakeRow{vals: []any{"org-abc", "admitted"}}, facts),
		ExecFn: func(_ context.Context, q string, _ ...any) (pgconn.CommandTag, error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(q, "INSERT INTO settlement_jobs"):
				intents++
			case strings.Contains(q, "INSERT INTO request_logs"):
				logs++
			case strings.Contains(q, "UPDATE request_admissions"):
				transitions++
			}
			return pgconn.NewCommandTag("INSERT 0 1"), nil
		},
	}
	c := NewWithCreditStore(&mockRedis{}, db, "events", silentLogger(), credits.NewStore(nil, silentLogger()))
	require.NoError(t, c.processMessage(t.Context(), redis.XMessage{ID: "52-1", Values: wire}))
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, intents)
	require.Equal(t, 1, logs)
	require.Equal(t, 1, transitions)
}
