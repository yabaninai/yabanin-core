package trcli

import (
	"encoding/json"

	"github.com/reireirei/yabanin/internal/packcoverage"
	"github.com/spf13/cobra"
)

func signedCoverageFor(cmd *cobra.Command, pathFlag, digestFlag, keyFlag string) (*packcoverage.Report, error) {
	path, err := packPreviewOption(cmd, pathFlag)
	if err != nil || path == "" {
		return nil, errPackPreview
	}
	digest, err := packPreviewOption(cmd, digestFlag)
	if err != nil || digest == "" {
		return nil, errPackPreview
	}
	verifier, err := packVerifierOption(cmd, keyFlag)
	if err != nil || verifier == nil {
		return nil, errPackPreview
	}
	preview, err := loadPackPreview(path, verifier)
	if err != nil || preview.meta.Digest != digest {
		return nil, errPackPreview
	}
	report := packcoverage.Signed(preview.verified)
	if report == nil {
		return nil, errPackPreview
	}
	return report, nil
}

func runPackCoverageCompare(cmd *cobra.Command) error {
	key := "trusted-key"
	count := 6
	if cmd.Flags().Changed("previous-trusted-key") {
		key = "previous-trusted-key"
		count++
	}
	if cmd.Flags().NFlag() != count {
		return errPackPreview
	}
	now, err := signedCoverageFor(cmd, "manifest", "expected-digest", "trusted-key")
	if err != nil {
		return err
	}
	before, err := signedCoverageFor(cmd, "previous-manifest", "expected-previous-digest", key)
	if err != nil || now.PackID != before.PackID || now.PackVersion == before.PackVersion || now.Digest == before.Digest {
		return errPackPreview
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(packcoverage.Compare(*now, *before)); err != nil {
		return errPackPreview
	}
	return nil
}
