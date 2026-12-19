package adminstore

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/jackc/pgx/v5"
)

// ErrAttemptConflict reports a replay that disagrees with sealed observations.
var ErrAttemptConflict = errors.New("attempt set conflicts with sealed observations")

const attemptColumns = `ordinal, hop, pass, candidate_id, provider, model_requested, outcome, no_send, http_status, termination, error_class, start_ms, first_byte_ms, end_ms`
const attemptPageSQL = `SELECT ` + attemptColumns + `, continuation::text FROM request_attempts
 WHERE org_id=$1::uuid AND invocation_id=$2::uuid AND ordinal>$3 ORDER BY ordinal LIMIT $4`

// AppendRequestAttempts publishes a terminal capture atomically. Retrying an identical
// normalized set succeeds; observations never outlive or recreate their log projection.
func (s *Store) AppendRequestAttempts(ctx context.Context, org, inv string, rowKey int64, c AttemptCapture) error {
	return s.withOrgTx(ctx, org, func(tx auditTx) error {
		return AppendRequestAttempts(ctx, tx, org, inv, rowKey, c)
	})
}

// AppendRequestAttempts joins the parent projection's transaction; a crash cannot
// acknowledge a terminal delivery while leaving its capture unsealed.
func AppendRequestAttempts(ctx context.Context, tx auditTx, org, inv string, rowKey int64, c AttemptCapture) error {
	records, coverage, err := c.Shape()
	if err != nil {
		return err
	}
	// Serialize replay with first delivery and with the exact parent's purge.
	var key int64
	err = tx.QueryRow(ctx, `SELECT id FROM request_logs WHERE org_id=$1::uuid AND invocation_id=$2::uuid AND id=$3 FOR UPDATE`, org, inv, rowKey).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var old string
	var version int
	err = tx.QueryRow(ctx, `SELECT coverage,schema_version FROM request_attempt_sets WHERE org_id=$1::uuid AND invocation_id=$2::uuid`, org, inv).Scan(&old, &version)
	if err == nil {
		if old != coverage || version != 1 {
			return ErrAttemptConflict
		}
		return compareSealedAttempts(ctx, tx, org, inv, records)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return insertAttemptSet(ctx, tx, org, inv, key, records, coverage)
}

func insertAttemptSet(ctx context.Context, tx auditTx, org, inv string, key int64, records []AttemptRecord, coverage string) error {
	_, err := tx.Exec(ctx, `INSERT INTO request_attempt_sets (row_key,org_id,invocation_id,schema_version,coverage) VALUES ($1,$2,$3,1,$4)`, key, org, inv, coverage)
	if err != nil {
		return err
	}
	for _, r := range records {
		_, err := tx.Exec(ctx, `INSERT INTO request_attempts (org_id,invocation_id,`+attemptColumns+`) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`, org, inv, r.Ordinal, r.Hop, r.Pass, r.CandidateID, r.Provider, r.ModelRequested, r.Outcome, r.NoSend, r.Status, r.Termination, r.ErrorClass, r.StartMS, r.FirstByteMS, r.EndMS)
		if err != nil {
			return err
		}
	}
	return nil
}

func compareSealedAttempts(ctx context.Context, tx auditTx, org, inv string, want []AttemptRecord) error {
	got, _, err := readAttemptRows(ctx, tx, org, inv, 0, MaxRequestAttempts)
	if err != nil {
		return err
	}
	if !slices.EqualFunc(got, want, func(a, b AttemptRecord) bool { return reflect.DeepEqual(a, b) }) {
		return ErrAttemptConflict
	}
	return nil
}

// The continuation is the opaque, random ID of the last returned row. It carries no
// user data; resolving it inside the same immutable set binds it to its ordinal.
func readAttemptRows(ctx context.Context, tx auditTx, org, inv string, after, limit int) ([]AttemptRecord, string, error) {
	rows, err := tx.Query(ctx, attemptPageSQL, org, inv, after, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var records []AttemptRecord
	var last, next string
	for rows.Next() {
		var r AttemptRecord
		var token string
		err = rows.Scan(&r.Ordinal, &r.Hop, &r.Pass, &r.CandidateID, &r.Provider, &r.ModelRequested, &r.Outcome, &r.NoSend, &r.Status, &r.Termination, &r.ErrorClass, &r.StartMS, &r.FirstByteMS, &r.EndMS, &token)
		if err != nil {
			return nil, "", err
		}
		if len(records) == limit {
			next = last
			continue
		}
		records = append(records, r)
		last = token
	}
	return records, next, rows.Err()
}
