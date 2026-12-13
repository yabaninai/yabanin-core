package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
)

// policyCacheRegime binds entries to the org's compiled plans and policy
// version. An empty fingerprint means no verified snapshot, so the cache
// must skip both lookup and write. Serving a hit still requires current
// policy checks.
func (gw *gateway) policyCacheRegime(ctx context.Context, orgID string) string {
	rt := gw.policyRuntime
	if rt == nil || rt.coldUnavailable || rt.mode == PolicyModeOff || orgID == "" {
		return ""
	}
	e := rt.requestOutcome(ctx, orgID).entry
	if e == nil {
		return ""
	}
	return policySnapshotFingerprint(e)
}

// policySnapshotFingerprint hashes the material identity of a compiled org
// policy snapshot: the store version when known (haveVer — the value the
// control-plane bumper publishes on every mutation), plus every compiled
// plan's identity (policy id, version, judge prompt version) in canonical
// order. Entries are immutable after load and replaced on reload, so equal
// inputs imply an equal snapshot; any attach, update or tighten yields a
// different digest. The digest is stable across replicas and restarts.
func policySnapshotFingerprint(e *orgPolicyEntry) string {
	buf := make([]byte, 0, 64+len(e.plans)*32)
	if e.haveVer {
		buf = append(buf, []byte(fmt.Sprintf("ver=%d\n", e.version))...)
	} else {
		buf = append(buf, "ver=unknown\n"...)
	}
	ids := make([]string, 0, len(e.plans))
	for _, p := range e.plans {
		ids = append(ids, fmt.Sprintf("plan=%s:%d:%s", p.policyID, p.version, p.judgeVersion))
	}
	sort.Strings(ids)
	for _, id := range ids {
		buf = append(buf, id...)
		buf = append(buf, '\n')
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8])
}
