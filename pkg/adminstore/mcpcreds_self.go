package adminstore

import (
	"context"
	"fmt"
	"time"
)

// MCPUserCredentialMetadata omits secret material, including the last-four mask.
type MCPUserCredentialMetadata struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// ListOwnMCPUserCredentials restricts the read to the agent's currently granted servers.
func (s *Store) ListOwnMCPUserCredentials(ctx context.Context, orgID, agentID string) ([]MCPUserCredentialMetadata, error) {
	var result []MCPUserCredentialMetadata
	err := s.withOrgTx(ctx, orgID, func(tx auditTx) error {
		rows, err := tx.Query(ctx, `SELECT u.id::text, s.name, u.created_at, u.expires_at
			FROM mcp_user_credentials u
			JOIN mcp_servers s ON s.id = u.server_id AND s.org_id = u.org_id
			JOIN mcp_server_grants g ON g.org_id = u.org_id AND g.agent_id = u.agent_key_id AND g.server_name = s.name
			WHERE u.org_id = $1::uuid AND u.agent_key_id = $2::uuid AND g.enabled
			ORDER BY u.created_at DESC, u.id`, orgID, agentID)
		if err != nil {
			return fmt.Errorf("list own mcp user credentials: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var row MCPUserCredentialMetadata
			if err := rows.Scan(&row.ID, &row.Name, &row.CreatedAt, &row.ExpiresAt); err != nil {
				return fmt.Errorf("scan mcp user credential metadata: %w", err)
			}
			result = append(result, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// DeleteOwnMCPUserCredential returns the ID from the mutation, so audit cannot name a different row.
func (s *Store) DeleteOwnMCPUserCredential(ctx context.Context, orgID, serverName, agentID string) (string, error) {
	var id string
	err := s.withOrgTx(ctx, orgID, func(tx auditTx) error {
		err := tx.QueryRow(ctx, `DELETE FROM mcp_user_credentials u USING mcp_servers s, mcp_server_grants g
			WHERE u.org_id = $1::uuid AND s.name = $2 AND u.agent_key_id = $3::uuid
			  AND s.id = u.server_id AND s.org_id = u.org_id
			  AND g.org_id = u.org_id AND g.agent_id = u.agent_key_id AND g.server_name = s.name AND g.enabled
			RETURNING u.id::text`, orgID, serverName, agentID).Scan(&id)
		if IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("delete own mcp user credential: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}
