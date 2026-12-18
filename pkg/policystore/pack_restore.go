package policystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrPackRestoreUnavailable indicates that a restore precondition was not met.
var ErrPackRestoreUnavailable = errors.New("policy pack restore unavailable")

// RestoreForOrg copies a disabled pack into a new active row without modifying existing rows.
func (s *Store) RestoreForOrg(ctx context.Context, orgID uuid.UUID, region string, disabledID uuid.UUID) (PackConfig, error) {
	if s.pool == nil {
		return PackConfig{}, ErrNoDB
	}
	if orgID == uuid.Nil || disabledID == uuid.Nil || !IsValidRegion(region) {
		return PackConfig{}, ErrPackRestoreUnavailable
	}

	pack, err := readPack(s.pool.QueryRow(ctx, `
		INSERT INTO policy_packs (org_id, region, pack_id, config, version)
		SELECT org_id, region, pack_id, config, version
		FROM policy_packs
		WHERE org_id = $1 AND region = $2 AND id = $3 AND NOT enabled
		ON CONFLICT (org_id, region) WHERE enabled = true DO NOTHING
		RETURNING `+packFields, orgID, region, disabledID))
	if errors.Is(err, pgx.ErrNoRows) {
		return PackConfig{}, ErrPackRestoreUnavailable
	}
	if err != nil {
		return PackConfig{}, fmt.Errorf("restore policy pack: %w", err)
	}
	return pack, nil
}
