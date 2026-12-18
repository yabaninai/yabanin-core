package trcli

import (
	"encoding/json"
	"io"

	"github.com/reireirei/yabanin/internal/packcoverage"
	"github.com/reireirei/yabanin/internal/packpreview"
	"github.com/spf13/cobra"
)

func signedPackFor(cmd *cobra.Command, pathFlag, digestFlag, keyFlag string) (packpreview.SignedPack, error) {
	path, err := packPreviewOption(cmd, pathFlag)
	if err != nil || path == "" {
		return packpreview.SignedPack{}, errPackPreview
	}
	digest, err := packPreviewOption(cmd, digestFlag)
	if err != nil || digest == "" {
		return packpreview.SignedPack{}, errPackPreview
	}
	verifier, err := packVerifierOption(cmd, keyFlag)
	if err != nil || verifier == nil {
		return packpreview.SignedPack{}, errPackPreview
	}
	preview, err := loadPackPreview(path, verifier)
	if err != nil || preview.meta.Digest != digest {
		return packpreview.SignedPack{}, errPackPreview
	}
	report := packcoverage.Signed(preview.verified)
	if report == nil {
		return packpreview.SignedPack{}, errPackPreview
	}
	return packpreview.SignedPack{Coverage: *report, Evaluator: preview.evaluator}, nil
}

func runSignedPackComparison(cmd *cobra.Command) error {
	key := "trusted-key"
	count := 6
	if cmd.Flags().Changed("previous-trusted-key") {
		key = "previous-trusted-key"
		count++
	}
	if cmd.Flags().NFlag() != count {
		return errPackPreview
	}
	now, err := signedPackFor(cmd, "manifest", "expected-digest", "trusted-key")
	if err != nil {
		return err
	}
	before, err := signedPackFor(cmd, "previous-manifest", "expected-previous-digest", key)
	if err != nil || now.Coverage.PackID != before.Coverage.PackID ||
		now.Coverage.PackVersion == before.Coverage.PackVersion || now.Coverage.Digest == before.Coverage.Digest {
		return errPackPreview
	}
	if cmd.Flags().Changed("compare-coverage") {
		return writeSignedComparison(cmd, packcoverage.Compare(now.Coverage, before.Coverage))
	}
	return compareSignedSample(cmd, now, before)
}

func compareSignedSample(cmd *cobra.Command, current, previous packpreview.SignedPack) error {
	input, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), packpreview.MaxSampleBytes+1))
	if err != nil {
		return errPackPreview
	}
	report, err := packpreview.Compare(cmd.Context(), current, previous, string(input))
	if err != nil {
		return errPackPreview
	}
	return writeSignedComparison(cmd, report)
}

func writeSignedComparison(cmd *cobra.Command, report any) error {
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(report); err != nil {
		return errPackPreview
	}
	return nil
}
