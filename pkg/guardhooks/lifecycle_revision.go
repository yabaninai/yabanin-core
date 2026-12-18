package guardhooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

// ManifestSHA256 returns the exact source binding. Built-in hooks have no manifest.
func (h *Hook) ManifestSHA256() string {
	if h == nil {
		return ""
	}
	return h.manifestSHA256
}

func sourceManifestHash(sources []PackSource) string {
	if len(sources) == 1 {
		sum := sha256.Sum256(sources[0].Manifest)
		return hex.EncodeToString(sum[:])
	}
	// Fixed-width leaves preserve source order without ambiguous concatenation.
	hash := sha256.New()
	hash.Write([]byte("guardpacks.v1/manifests\x00"))
	for _, source := range sources {
		sum := sha256.Sum256(source.Manifest)
		hash.Write(sum[:])
	}
	return hex.EncodeToString(hash.Sum(nil))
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
