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

// RestoreForOrg copies the latest disabled pack into a new active row.
func (s *Store) RestoreForOrg(ctx context.Context, orgID uuid.UUID, region string, disabledID uuid.UUID) (PackConfig, error) {
	if s.pool == nil {
		return PackConfig{}, ErrNoDB
	}
	if orgID == uuid.Nil || disabledID == uuid.Nil || !IsValidRegion(region) {
		return PackConfig{}, ErrPackRestoreUnavailable
	}

	var pack PackConfig
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var err error
		pack, err = copyDisabledPack(ctx, tx, orgID, region, disabledID)
		if err != nil {
			return err
		}
		return checkLastDisable(ctx, tx, disabledID)
	})
	if err != nil {
		return PackConfig{}, err
	}
	return pack, nil
}

func copyDisabledPack(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, region string, disabledID uuid.UUID) (PackConfig, error) {
	pack, err := readPack(tx.QueryRow(ctx, `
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

// The unique index now holds the active slot. A fresh snapshot also sees
// replacements disabled while the insert was waiting on that index.
func checkLastDisable(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var latest bool
	err := tx.QueryRow(ctx, `
		SELECT NOT EXISTS (
			SELECT 1 FROM policy_packs AS other
			WHERE other.org_id = source.org_id AND other.region = source.region
			  AND other.id <> source.id AND NOT other.enabled
			  AND other.updated_at >= source.updated_at
		)
		FROM policy_packs AS source WHERE source.id = $1 AND NOT source.enabled
	`, id).Scan(&latest)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !latest) {
		return ErrPackRestoreUnavailable
	}
	if err != nil {
		return fmt.Errorf("check latest disabled policy pack: %w", err)
	}
	return nil
}
