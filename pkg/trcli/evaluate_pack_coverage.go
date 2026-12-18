package trcli

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/spf13/cobra"
)

type packCoverageReport struct {
	PackID      string                 `json:"pack_id"`
	PackVersion string                 `json:"pack_version"`
	Digest      string                 `json:"digest"`
	KeyID       string                 `json:"key_id"`
	Scenarios   []packCoverageScenario `json:"scenarios"`
}

type packCoverageScenario struct {
	EvID   string `json:"ev_id"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

func validPackCoverageOptions(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	return flags.NFlag() == 4 && flags.Changed("manifest") &&
		flags.Changed("trusted-key") && flags.Changed("expected-digest")
}

func packCoverageScenarios(manifest guardhooks.PackManifest) []packCoverageScenario {
	states := manifest.CoverageStates()
	reasons := make(map[string]string, len(manifest.NotCovered))
	for _, entry := range manifest.NotCovered {
		reasons[entry.EvID] = entry.Reason
	}
	rows := make([]packCoverageScenario, 0, len(states))
	for _, id := range slices.Sorted(maps.Keys(states)) {
		rows = append(rows, packCoverageScenario{EvID: id, State: states[id], Reason: reasons[id]})
	}
	return rows
}

func writePackCoverage(cmd *cobra.Command, current *loadedPreview) error {
	report := packCoverageReport{
		PackID: current.meta.PackID, PackVersion: current.meta.PackVersion,
		Digest: current.meta.Digest, KeyID: current.meta.KeyID,
		Scenarios: packCoverageScenarios(current.manifest),
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
		return errPackPreview
	}
	return nil
}
