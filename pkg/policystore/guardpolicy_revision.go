package policystore

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

var manifestSHA256 = regexp.MustCompile("^[0-9a-f]{64}$")

// Selection preserves the unpinned state of existing installations.
func (s GuardPackState) Selection() guardhooks.PackRevision {
	version := s.ActiveVersion
	if version == "" {
		version = guardhooks.BuiltinChainVersion
	}
	return guardhooks.PackRevision{Version: version, ManifestSHA256: s.ActiveManifestSHA256, Revision: s.Revision}
}

func validGuardPackTarget(to guardhooks.PackRevision) bool {
	if to.Version == "" || to.Revision != 0 {
		return false
	}
	if to.Version == guardhooks.BuiltinChainVersion {
		return to.ManifestSHA256 == ""
	}
	return manifestSHA256.MatchString(to.ManifestSHA256)
}

// CompareAndSwapRevision advances the label, proof and rollback point in one write.
func (c *GuardPolicyCAS) CompareAndSwapRevision(ctx context.Context, from, to guardhooks.PackRevision) error {
	if from.Version == "" || from.Revision < 0 || !validGuardPackTarget(to) {
		return errors.New("invalid guard pack revision transition")
	}
	if from.Version == to.Version {
		return ErrGuardPackConflict
	}
	if c == nil || c.pool == nil {
		return ErrNoDB
	}
	// Only the initial built-in chain can bootstrap a missing row.
	query := `UPDATE guard_pack_state SET
			previous_version = active_version,
			previous_manifest_sha256 = active_manifest_sha256,
			active_version = $4, active_manifest_sha256 = $5,
			revision = revision + 1, updated_at = now()
		WHERE id = 1 AND active_version = $1 AND active_manifest_sha256 = $2 AND revision = $3`
	if from == (guardhooks.PackRevision{Version: guardhooks.BuiltinChainVersion}) {
		query = `INSERT INTO guard_pack_state
			(id, previous_version, previous_manifest_sha256, revision, active_version, active_manifest_sha256)
			VALUES (1, $1, $2, $3::bigint + 1, $4, $5)
			ON CONFLICT (id) DO UPDATE SET
				previous_version = guard_pack_state.active_version,
				previous_manifest_sha256 = guard_pack_state.active_manifest_sha256,
				active_version = EXCLUDED.active_version,
				active_manifest_sha256 = EXCLUDED.active_manifest_sha256,
				revision = EXCLUDED.revision, updated_at = now()
			WHERE guard_pack_state.active_version = $1 AND guard_pack_state.active_manifest_sha256 = $2
				AND guard_pack_state.revision = $3`
	}
	tag, err := c.pool.Exec(ctx, query, from.Version, from.ManifestSHA256, from.Revision, to.Version, to.ManifestSHA256)
	if err != nil {
		return fmt.Errorf("guard pack revision CAS: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrGuardPackConflict
	}
	return nil
}
