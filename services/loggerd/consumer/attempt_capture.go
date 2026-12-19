package consumer

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/attemptmeta"
)

// Telemetry isn't a charge input. Replay trusts only the committed copy, even
// when the live notification lost or acquired optional enrichment in transit.
func takeAttemptCapture(facts map[string]any) *attemptmeta.AttemptCapture {
	v, ok := facts[attemptmeta.Field]
	if !ok {
		return nil
	}
	delete(facts, attemptmeta.Field)
	raw, _ := v.(string)
	c, err := attemptmeta.Decode(raw)
	if err != nil {
		return &attemptmeta.AttemptCapture{LifecycleComplete: false}
	}
	return c
}

func sealAttemptCapture(ctx context.Context, tx InboxTx, ev requestEvent) error {
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", ev.orgID); err != nil {
		return err
	}
	var key int64
	if err := tx.QueryRow(ctx, `SELECT id FROM request_logs WHERE org_id=$1::uuid AND invocation_id=$2::uuid`, ev.orgID, ev.invocationID).Scan(&key); err != nil {
		return err
	}
	full, ok := tx.(interface {
		InboxTx
		Query(context.Context, string, ...any) (pgx.Rows, error)
	})
	if !ok {
		return errors.New("attempt projection requires a queryable delivery transaction")
	}
	return adminstore.AppendRequestAttempts(ctx, full, ev.orgID, ev.invocationID, key, *ev.attemptCapture)
}
