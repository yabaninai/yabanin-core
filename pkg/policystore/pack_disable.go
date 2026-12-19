package policystore

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Undo must distinguish sequential disables even after a clock adjustment.
const disablePackSQL = `
	UPDATE policy_packs AS p
	SET enabled = false, updated_at = GREATEST(
		clock_timestamp(), p.updated_at + interval '1 microsecond',
		(SELECT max(h.updated_at) + interval '1 microsecond'
		 FROM policy_packs AS h
		 WHERE h.org_id = p.org_id AND h.region = p.region AND NOT h.enabled)
	)
	WHERE p.enabled`

// DeleteForOrgAt disables an active policy pack only if its timestamp still matches.
func (s *Store) DeleteForOrgAt(ctx context.Context, orgID, id uuid.UUID, updatedAt time.Time) (bool, error) {
	if s.pool == nil {
		return false, ErrNoDB
	}
	updatedAt = updatedAt.UTC()
	if orgID == uuid.Nil || id == uuid.Nil || updatedAt.IsZero() ||
		updatedAt.Year() < 1 || updatedAt.Year() > 9999 || updatedAt.Nanosecond()%1000 != 0 {
		return false, nil
	}
	result, err := s.pool.Exec(ctx, disablePackSQL+`
		AND org_id = $1 AND id = $2 AND updated_at = $3
	`, orgID, id, updatedAt)
	if err != nil {
		return false, fmt.Errorf("disable policy pack: %w", err)
	}
	return result.RowsAffected() == 1, nil
}
