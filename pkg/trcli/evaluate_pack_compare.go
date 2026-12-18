package trcli

import (
	"encoding/json"
	"slices"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/spf13/cobra"
)

type packPreviewComparison struct {
	ComparisonAtLimit bool `json:"comparison_at_limit"`
	packPreviewReport
	Previous       packPreviewReport `json:"previous"`
	MatchesChanged bool              `json:"matches_changed"`
}

func previousPackPreview(cmd *cobra.Command, id string, verifier guardhooks.SignatureVerifier) (*loadedPreview, error) {
	digest, err := packPreviewOption(cmd, "expected-previous-digest")
	if err != nil {
		return nil, err
	}
	if !cmd.Flags().Changed("previous-manifest") {
		if digest != "" {
			return nil, errPackPreview
		}
		return nil, nil
	}
	path, err := cmd.Flags().GetString("previous-manifest")
	if err != nil || path == "" {
		return nil, errPackPreview
	}
	previous, err := loadPackPreview(path, verifier)
	if err != nil || previous.meta.PackID != id {
		return nil, errPackPreview
	}
	if digest != "" && digest != previous.meta.Digest {
		return nil, errPackPreview
	}
	return previous, nil
}

func writePackPreview(cmd *cobra.Command, current packPreviewReport, previous *loadedPreview, text string) error {
	var output any = current
	if previous != nil {
		old, err := previous.evaluate(cmd, text)
		if err != nil {
			return err
		}
		output = packPreviewComparison{
			ComparisonAtLimit: current.AtLimit || old.AtLimit,
			packPreviewReport: current, Previous: old, MatchesChanged: !slices.Equal(current.Matches, old.Matches),
		}
	}
	if err := json.NewEncoder(cmd.OutOrStdout()).Encode(output); err != nil {
		return errPackPreview
	}
	return nil
}
