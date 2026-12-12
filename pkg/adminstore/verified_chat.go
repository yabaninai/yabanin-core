package adminstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/reireirei/yabanin/pkg/encryption"
)

// ErrChatRevision means a different writer changed the route while the probe ran.
var ErrChatRevision = errors.New("chat route revision changed")

// ActivateVerifiedChat installs only a successfully probed binding. A zero
// revision creates a new name. Every replacement requires the revision that
// the operator saw before starting the probe.
func (s *Store) ActivateVerifiedChat(ctx context.Context, route OrgCustomModel) (int, error) {
	if s.enc == nil || route.UpstreamAPIKey == "" {
		return 0, errors.New("verified routes require an encrypted credential")
	}
	sealed, err := s.enc.Encrypt(route.UpstreamAPIKey)
	if err != nil {
		return 0, fmt.Errorf("encrypt verified credential: %w", err)
	}
	var revision int
	err = s.withOrgTx(ctx, route.OrgID, func(tx auditTx) error {
		if err := stageVerifiedChat(ctx, tx, route, sealed); err != nil {
			return err
		}
		// Stage and activate in one transaction. The trigger first clears
		// any old proof when the binding changes.
		return tx.QueryRow(ctx, `UPDATE org_custom_models
            SET enabled = true, chat_verified_at = clock_timestamp()
            WHERE org_id = $1::uuid AND model_name = $2
            RETURNING key_version`, route.OrgID, route.ModelName).Scan(&revision)
	})
	return revision, err
}

func stageVerifiedChat(ctx context.Context, tx auditTx, route OrgCustomModel, sealed string) error {
	// A successful chat probe cannot establish a replacement endpoint's region.
	query := `UPDATE org_custom_models SET provider=$3, upstream_url=$4, region='GLOBAL',
        upstream_api_key=$5, key_last4=$6, key_version=key_version+1,
        enabled=false, updated_at=now()
        WHERE org_id=$1::uuid AND model_name=$2 AND key_version=$7`
	if route.KeyVersion == 0 {
		query = `INSERT INTO org_custom_models
            (org_id,model_name,display_name,provider,upstream_url,upstream_api_key,key_last4,key_version,enabled)
            VALUES ($1::uuid,$2,$2,$3,$4,$5,$6,$7::integer+1,false)
            ON CONFLICT (org_id,model_name) DO NOTHING`
	}
	tag, err := tx.Exec(ctx, query, route.OrgID, route.ModelName, route.Provider,
		route.UpstreamURL, sealed, last4(&route.UpstreamAPIKey), route.KeyVersion)
	if err != nil {
		return fmt.Errorf("stage verified route: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrChatRevision
	}
	return nil
}

// DisableVerifiedChat invalidates pending replacements as well as the active proof.
func (s *Store) DisableVerifiedChat(ctx context.Context, org, name string, revision int) error {
	return s.withOrgTx(ctx, org, func(tx auditTx) error {
		tag, err := tx.Exec(ctx, `UPDATE org_custom_models SET enabled=false,
            key_version=key_version+1, updated_at=now()
            WHERE org_id=$1::uuid AND model_name=$2 AND key_version=$3
            AND enabled AND chat_verified_at IS NOT NULL`, org, name, revision)
		if err != nil {
			return fmt.Errorf("disable verified route: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return ErrChatRevision
		}
		return nil
	})
}

// VerifiedChat returns a fresh, scoped binding. A missing or inactive row
// has an empty model name. A storage or decryption failure remains terminal.
func (s *Store) VerifiedChat(ctx context.Context, org, name string) (OrgCustomModel, error) {
	var m OrgCustomModel
	err := s.withOrgTx(ctx, org, func(tx auditTx) error {
		return scanOrgCustomModel(tx.QueryRow(ctx, `
            SELECT id::text,org_id::text,model_name,display_name,tier,
                upstream_url,upstream_api_key,key_last4,provider,
                COALESCE(upstream_timeout_ms,0),region,enabled,key_version,created_at,updated_at
            FROM org_custom_models WHERE org_id=$1::uuid AND model_name=$2
              AND enabled AND chat_verified_at IS NOT NULL`, org, name), &m)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return OrgCustomModel{}, nil
	}
	if err != nil {
		return OrgCustomModel{}, fmt.Errorf("read verified chat route: %w", err)
	}
	if s.enc == nil || !encryption.IsEncrypted(m.UpstreamAPIKey) {
		return OrgCustomModel{}, errors.New("missing encrypted chat credential")
	}
	m.UpstreamAPIKey, err = s.enc.Decrypt(m.UpstreamAPIKey)
	if err != nil || m.UpstreamAPIKey == "" {
		return OrgCustomModel{}, errors.New("cannot read verified chat credential")
	}
	return m, nil
}

// ChatRevision checks the organization and expected revision before spending
// a provider request. Activation repeats the revision check atomically.
func (s *Store) ChatRevision(ctx context.Context, org, name string) (int, error) {
	var revision int
	if s.enc == nil {
		return 0, errors.New("encrypted credential store unavailable")
	}
	err := s.withOrgTx(ctx, org, func(tx auditTx) error {
		return tx.QueryRow(ctx, `SELECT COALESCE((SELECT key_version FROM org_custom_models
            WHERE org_id=$1::uuid AND model_name=$2),0) FROM organizations WHERE id=$1::uuid`, org, name).Scan(&revision)
	})
	return revision, err
}

// ChatAliases returns only exact, enabled targets. A local name, even a
// disabled one, takes precedence over a global alias in this organization.
func (s *Store) ChatAliases(ctx context.Context, org string) ([]ModelAlias, error) {
	var aliases []ModelAlias
	err := s.withOrgTx(ctx, org, func(tx auditTx) error {
		rows, err := tx.Query(ctx, `
   SELECT a.alias, a.target_model FROM model_aliases a
   JOIN models_registry m ON m.model_name=a.target_model AND m.enabled
   WHERE right(a.alias,1)<>'*' AND NOT EXISTS (
     SELECT 1 FROM org_custom_models local_model
     WHERE local_model.org_id=$1::uuid AND local_model.model_name=a.alias
   ) ORDER BY a.alias`, org)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a ModelAlias
			if err := rows.Scan(&a.Alias, &a.TargetModel); err != nil {
				return err
			}
			aliases = append(aliases, a)
		}
		return rows.Err()
	})
	return aliases, err
}
