// Package policystore provides policy-pack CRUD operations backed by Postgres.
package policystore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/reireirei/yabanin/pkg/policy"
)

// Store provides access to policy-pack and residency-region data.
type Store struct {
	pool *pgxpool.Pool
}

// New creates a new policy store.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

const packFields = "id, org_id, region, pack_id, config, version, enabled, created_at, updated_at"

func readPack(row pgx.Row) (PackConfig, error) {
	var c PackConfig
	var orgID uuid.UUID
	err := row.Scan(&c.ID, &orgID, &c.Region, &c.PackID, &c.Config, &c.Version, &c.Enabled, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return PackConfig{}, err
	}
	c.OrgID = &orgID
	c.CreatedAt = c.CreatedAt.UTC()
	c.UpdatedAt = c.UpdatedAt.UTC()
	return c, nil
}

// Upsert preserves the active-by-default contract for callers without an enabled flag.
func (s *Store) Upsert(ctx context.Context, c PackConfig) (PackConfig, error) {
	c.Enabled = true
	return s.SaveForOrg(ctx, c)
}

type packWriter interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func putActive(ctx context.Context, db packWriter, c PackConfig) (PackConfig, error) {
	return readPack(db.QueryRow(ctx, `
		INSERT INTO policy_packs (org_id, region, pack_id, config)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (org_id, region) WHERE enabled = true DO UPDATE
			SET pack_id = EXCLUDED.pack_id,
			    config = EXCLUDED.config,
			    updated_at = GREATEST(clock_timestamp(), policy_packs.updated_at + interval '1 microsecond')
		RETURNING `+packFields, *c.OrgID, c.Region, c.PackID, c.Config))
}

// SaveForOrg honors the explicit enabled state provided by the admin API.
func (s *Store) SaveForOrg(ctx context.Context, c PackConfig) (PackConfig, error) {
	if s.pool == nil {
		return PackConfig{}, ErrNoDB
	}
	if c.OrgID == nil || *c.OrgID == uuid.Nil {
		return PackConfig{}, fmt.Errorf("organization id is required")
	}
	if !IsValidRegion(c.Region) {
		return PackConfig{}, fmt.Errorf("invalid region %q: must be SG, IN, or ID", c.Region)
	}
	if c.Enabled {
		pack, err := putActive(ctx, s.pool, c)
		if err != nil {
			return PackConfig{}, fmt.Errorf("upsert policy pack: %w", err)
		}
		return pack, nil
	}
	// Only active rows participate in the unique index. Resolve the current
	// identity under that index and disable it before the transaction commits.
	var saved PackConfig
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		row, err := putActive(ctx, tx, c)
		if err != nil {
			return err
		}
		saved, err = readPack(tx.QueryRow(ctx, `
			UPDATE policy_packs SET enabled = false
			WHERE org_id = $1 AND id = $2 RETURNING `+packFields, *c.OrgID, row.ID))
		return err
	})
	if err != nil {
		return PackConfig{}, fmt.Errorf("save disabled policy pack: %w", err)
	}
	return saved, nil
}

// GetByOrgRegion retrieves the active policy pack for an organization and region.
func (s *Store) GetByOrgRegion(ctx context.Context, orgID, region string) (*PackConfig, error) {
	if s.pool == nil {
		return nil, ErrNoDB
	}
	pack, err := readPack(s.pool.QueryRow(ctx, `
		SELECT `+packFields+` FROM policy_packs
		WHERE org_id::text = $1 AND region = $2 AND enabled = true
	`, orgID, region))
	if err != nil {
		return nil, fmt.Errorf("get policy pack: %w", err)
	}
	return &pack, nil
}

// List returns active policy packs for an organization.
func (s *Store) List(ctx context.Context, orgID string) ([]PackConfig, error) {
	if s.pool == nil {
		return nil, ErrNoDB
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+packFields+` FROM policy_packs
		WHERE org_id::text = $1 AND enabled = true ORDER BY region
	`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list policy packs: %w", err)
	}
	defer rows.Close()
	var records []PackConfig
	for rows.Next() {
		pack, err := readPack(rows)
		if err != nil {
			return nil, fmt.Errorf("scan policy pack: %w", err)
		}
		records = append(records, pack)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy packs: %w", err)
	}
	return records, nil
}

// DeleteForOrg disables an active row only within the requested organization.
func (s *Store) DeleteForOrg(ctx context.Context, orgID, id uuid.UUID) (bool, error) {
	if s.pool == nil {
		return false, ErrNoDB
	}
	result, err := s.pool.Exec(ctx, `
		UPDATE policy_packs SET enabled = false, updated_at = now()
		WHERE org_id = $1 AND id = $2 AND enabled
	`, orgID, id)
	if err != nil {
		return false, fmt.Errorf("disable policy pack: %w", err)
	}
	return result.RowsAffected() == 1, nil
}

// Delete disables a policy pack by its record ID.
func (s *Store) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE policy_packs SET enabled = false, updated_at = now()
		WHERE id = $1
	`, id)
	if err != nil {
		return fmt.Errorf("delete policy pack: %w", err)
	}
	return nil
}

// PackConfig is the API-facing config for a policy pack override.
type PackConfig struct {
	ID        uuid.UUID       `json:"id,omitempty"`
	OrgID     *uuid.UUID      `json:"org_id,omitempty"` // passed in from handler
	Region    string          `json:"region"`
	PackID    string          `json:"pack_id"`
	Config    json.RawMessage `json:"config"`
	Version   int             `json:"version"`
	Enabled   bool            `json:"enabled"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// ErrNoDB is returned when the store has no database pool.
var ErrNoDB = fmt.Errorf("policystore: no database pool configured")

// IsValidRegion checks if a region string is a recognized Asia region (SG/IN/ID).
func IsValidRegion(r string) bool {
	return r == "SG" || r == "IN" || r == "ID"
}

// PolicyPackRecord represents a row from the policy_packs table.
type PolicyPackRecord struct {
	ID        uuid.UUID      `db:"id"`
	OrgID     uuid.UUID      `db:"org_id"`
	Region    string         `db:"region"`
	PackID    string         `db:"pack_id"`
	Config    map[string]any `db:"config"`
	Version   int            `db:"version"`
	Enabled   bool           `db:"enabled"`
	CreatedAt time.Time      `db:"created_at"`
	UpdatedAt time.Time      `db:"updated_at"`
}

// GetPolicyPacks retrieves all enabled policy packs for an org.
func (s *Store) GetPolicyPacks(ctx context.Context, orgID string) ([]PolicyPackRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, org_id, region, pack_id, config, version, enabled, created_at, updated_at
		FROM policy_packs
		WHERE org_id::text = $1 AND enabled = true
		ORDER BY region
	`, orgID)
	if err != nil {
		return nil, fmt.Errorf("get policy packs: %w", err)
	}
	defer rows.Close()

	var records []PolicyPackRecord
	for rows.Next() {
		var r PolicyPackRecord
		if err := rows.Scan(&r.ID, &r.OrgID, &r.Region, &r.PackID,
			&r.Config, &r.Version, &r.Enabled, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan policy pack: %w", err)
		}
		if r.Config == nil {
			r.Config = make(map[string]any)
		}
		records = append(records, r)
	}
	return records, nil
}

// UpsertPolicyPack creates or updates a policy pack for an org.
func (s *Store) UpsertPolicyPack(ctx context.Context, orgID, region, packID string, rules policy.ResidencyRule) error {
	configJSON := map[string]any{
		"allowed_jurisdictions":  rules.AllowedJurisdictions,
		"allowed_model_families": rules.AllowedModelFamilies,
		"data_residency":         string(rules.DataResidency),
		"cross_border_allowed":   rules.CrossBorderAllowed,
		"blacklisted_countries":  rules.BlacklistedCountries,
	}

	_, err := s.pool.Exec(ctx, `
		INSERT INTO policy_packs (org_id, region, pack_id, config)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (org_id, region) WHERE enabled = true DO UPDATE
			SET pack_id = EXCLUDED.pack_id,
			    config = EXCLUDED.config,
			    updated_at = GREATEST(clock_timestamp(), policy_packs.updated_at + interval '1 microsecond')
	`, orgID, region, packID, configJSON)
	if err != nil {
		return fmt.Errorf("upsert policy pack: %w", err)
	}
	return nil
}

// DeletePolicyPack disables a policy pack for an org.
func (s *Store) DeletePolicyPack(ctx context.Context, orgID string, region string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE policy_packs SET enabled = false, updated_at = now()
		WHERE org_id::text = $1 AND region = $2
	`, orgID, region)
	if err != nil {
		return fmt.Errorf("delete policy pack: %w", err)
	}
	return nil
}

// GetOrgResidencyRegion returns the residency region for an org.
func (s *Store) GetOrgResidencyRegion(ctx context.Context, orgID string) (*string, error) {
	var region *string
	err := s.pool.QueryRow(ctx, `
		SELECT residency_region FROM organizations WHERE id::text = $1
	`, orgID).Scan(&region)
	if err != nil {
		return nil, fmt.Errorf("get org residency: %w", err)
	}
	return region, nil
}

// UpdateOrgResidencyRegion sets the residency region for an org.
func (s *Store) UpdateOrgResidencyRegion(ctx context.Context, orgID string, newRegion string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE organizations SET residency_region = $1, updated_at = now()
		WHERE id::text = $2
	`, newRegion, orgID)
	if err != nil {
		return fmt.Errorf("update org residency: %w", err)
	}
	return nil
}
