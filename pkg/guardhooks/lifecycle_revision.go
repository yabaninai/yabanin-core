package guardhooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
)

// PackRevision binds a deployment's version label to the exact reviewed manifests.
// Revision zero identifies an initial or legacy, unpinned selection.
type PackRevision struct {
	Version        string
	ManifestSHA256 string
	Revision       int64
}

// PolicyRevisionCAS compares the entire current selection and assigns the next revision.
type PolicyRevisionCAS interface {
	CompareAndSwapRevision(ctx context.Context, from, to PackRevision) error
}

// NewPackLifecycleAtRevision restores the expected selection before loading the local files.
func NewPackLifecycleAtRevision(current PackRevision, mode Mode, policy PolicyVersionCAS, verifier SignatureVerifier) *PackLifecycle {
	p := NewPackLifecycleWithVerifier(current.Version, mode, policy, verifier)
	p.currentSHA256, p.revision = current.ManifestSHA256, current.Revision
	return p
}

// Selection returns the precondition for the next activation or rollback.
func (p *PackLifecycle) Selection() PackRevision {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return PackRevision{Version: p.current, ManifestSHA256: p.currentSHA256, Revision: p.revision}
}

// ManifestSHA256 returns the exact source binding. Built-in hooks have no manifest.
func (h *Hook) ManifestSHA256() string {
	if h == nil {
		return ""
	}
	return h.manifestSHA256
}

func (p *PackLifecycle) validateStagedIdentities(packs []VerifiedPack) error {
	if _, durable := p.policy.(PolicyRevisionCAS); !durable {
		return nil
	}
	for _, pack := range packs {
		if !ValidDurablePackID(pack.Manifest.PackID) {
			return errors.New("guard pack stage: invalid durable pack ID")
		}
		if !ValidDurablePackVersion(pack.Manifest.PackVersion) {
			return errors.New("guard pack stage: invalid durable pack version")
		}
	}
	return nil
}

func sourceManifestHash(sources []PackSource, verified []VerifiedPack) (string, error) {
	if len(sources) == 1 {
		sum := sha256.Sum256(sources[0].Manifest)
		return hex.EncodeToString(sum[:]), nil
	}
	// Replicas resolve the sorted evaluator IDs, not the writer's input order.
	leaves := make(map[string][sha256.Size]byte, len(sources))
	for i, source := range sources {
		id := verified[i].Manifest.PackID
		if _, exists := leaves[id]; exists {
			return "", errors.New("guard pack load: multiple manifests share one pack ID")
		}
		leaves[id] = sha256.Sum256(source.Manifest)
	}
	hash := sha256.New()
	hash.Write([]byte("guardpacks.v1/manifests\x00"))
	for _, id := range slices.Sorted(maps.Keys(leaves)) {
		sum := leaves[id]
		hash.Write(sum[:])
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (p *PackLifecycle) commitSelection(ctx context.Context, version string, hook *Hook) error {
	cas, ok := p.policy.(PolicyRevisionCAS)
	if !ok {
		if p.revision != 0 || p.currentSHA256 != "" {
			return errors.New("guard pack policy store cannot compare a pinned revision")
		}
		return p.policy.CompareAndSwap(ctx, p.current, version)
	}
	from := PackRevision{Version: p.current, ManifestSHA256: p.currentSHA256, Revision: p.revision}
	to := PackRevision{Version: version, ManifestSHA256: hook.ManifestSHA256()}
	if err := cas.CompareAndSwapRevision(ctx, from, to); err != nil {
		return err
	}
	p.revision++
	p.currentSHA256 = to.ManifestSHA256
	return nil
}

// A migrated version label cannot authorize new bytes as a rollback target.
func (p *PackLifecycle) unpinnedPrior(version string) error {
	_, durable := p.policy.(PolicyRevisionCAS)
	if durable && p.revision == 0 && version != "" && version != BuiltinChainVersion {
		return errors.New("previous guard pack has no durable manifest hash")
	}
	return nil
}
