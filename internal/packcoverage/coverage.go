// Package packcoverage projects a publisher's signed scenario declarations.
package packcoverage

import (
	"maps"
	"slices"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

// Report binds the declared scenarios to the verified payload and signer.
type Report struct {
	PackID      string     `json:"pack_id"`
	PackVersion string     `json:"pack_version"`
	Digest      string     `json:"digest"`
	KeyID       string     `json:"key_id"`
	Scenarios   []Scenario `json:"scenarios"`
}

// Scenario leaves Reason empty for covered and unknown states.
type Scenario struct {
	EVID   string `json:"ev_id"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// Signed takes a successful detector load and returns nil for unsigned packs.
// The loader must verify the signature, files and referenced rules first.
func Signed(verified guardhooks.VerifiedPack) *Report {
	manifest := verified.Manifest
	if manifest.Signature == nil {
		return nil
	}
	states := manifest.CoverageStates()
	reasons := make(map[string]string, len(manifest.NotCovered))
	for _, entry := range manifest.NotCovered {
		reasons[entry.EvID] = entry.Reason
	}
	rows := make([]Scenario, 0, len(states))
	for _, id := range slices.Sorted(maps.Keys(states)) {
		rows = append(rows, Scenario{EVID: id, State: states[id], Reason: reasons[id]})
	}
	return &Report{
		PackID: manifest.PackID, PackVersion: manifest.PackVersion,
		Digest: verified.Digest, KeyID: manifest.Signature.KeyID, Scenarios: rows,
	}
}
