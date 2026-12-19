package trcli

import (
	"encoding/json"

	"github.com/reireirei/yabanin/internal/packcoverage"
	"github.com/spf13/cobra"
)

func validPackCoverageOptions(cmd *cobra.Command) bool {
	flags := cmd.Flags()
	return flags.NFlag() == 4 && flags.Changed("manifest") &&
		flags.Changed("trusted-key") && flags.Changed("expected-digest")
}

func writePackCoverage(cmd *cobra.Command, current *loadedPreview) error {
	report := packcoverage.Signed(current.verified)
	if report == nil {
		return errPackPreview
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
		return errPackPreview
	}
	return nil
}
