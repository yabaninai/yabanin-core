package policystore

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrPackExists indicates that the organization and region already have an active policy pack.
var ErrPackExists = errors.New("active policy pack already exists")

// CreateForOrg inserts an enabled policy pack without modifying existing rows.
func (s *Store) CreateForOrg(ctx context.Context, c PackConfig) (PackConfig, error) {
	if s.pool == nil {
		return PackConfig{}, ErrNoDB
	}
	if c.OrgID == nil || *c.OrgID == uuid.Nil {
		return PackConfig{}, errors.New("organization id is required")
	}
	if !IsValidRegion(c.Region) {
		return PackConfig{}, fmt.Errorf("invalid region %q: must be SG, IN, ID, or JP", c.Region)
	}
	if !c.Enabled {
		return PackConfig{}, errors.New("policy pack must be enabled")
	}

	pack, err := readPack(s.pool.QueryRow(ctx, `
		INSERT INTO policy_packs (org_id, region, pack_id, config)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (org_id, region) WHERE enabled = true DO NOTHING
		RETURNING `+packFields, *c.OrgID, c.Region, c.PackID, c.Config))
	if errors.Is(err, pgx.ErrNoRows) {
		return PackConfig{}, ErrPackExists
	}
	if err != nil {
		return PackConfig{}, fmt.Errorf("create policy pack: %w", err)
	}
	return pack, nil
}
