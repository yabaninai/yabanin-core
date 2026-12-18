package policystore

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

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
	result, err := s.pool.Exec(ctx, `
		UPDATE policy_packs SET enabled = false, updated_at = GREATEST(clock_timestamp(), updated_at + interval '1 microsecond')
		WHERE org_id = $1 AND id = $2 AND enabled AND updated_at = $3
	`, orgID, id, updatedAt)
	if err != nil {
		return false, fmt.Errorf("disable policy pack: %w", err)
	}
	return result.RowsAffected() == 1, nil
}
