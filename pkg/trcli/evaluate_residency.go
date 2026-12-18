package trcli

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/spf13/cobra"
)

var (
	errResidencyPreview = errors.New("residency preview: invalid input or evaluation failed")
	residencyRegionRE   = regexp.MustCompile(`^[A-Z]{2}$`)
	residencyFamilyRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

type residencyPreviewFlags struct {
	dir, id, digest, region, modelRegion, family []string
	previousDir, previousDigest                  []string
}

type residencyComparisonResult struct {
	residencyPreviewResult
	Previous        residencyPreviewResult `json:"previous"`
	DecisionChanged bool                   `json:"decision_changed"`
}

type residencyPreviewResult struct {
	PackID      string        `json:"pack_id"`
	PackVersion string        `json:"pack_version"`
	Digest      string        `json:"digest"`
	Region      policy.Region `json:"region"`
	Allowed     bool          `json:"allowed"`
	Reason      string        `json:"reason"`
	Violations  []string      `json:"violations"`
	Offline     bool          `json:"offline"`
	Activated   bool          `json:"activated"`
}

func evaluateResidencyCmd() *cobra.Command {
	var input residencyPreviewFlags
	cmd := &cobra.Command{
		Use:   "residency",
		Short: "Preview a local residency pack offline without activation",
		Long: `Evaluate the defaults in <dir>/<pack-id>.json offline without activation.
Pin the raw file bytes with --expected-digest and supply each option once.
Optionally compare with --previous-dir and --expected-previous-digest.
Allow and deny both exit successfully. Read the allowed field in the JSON
result to distinguish them. This preview applies no organization overrides.`,
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			want := 6
			if cmd.Flags().Changed("previous-dir") {
				want += 2
			}
			if len(args) != 0 || cmd.Flags().NFlag() != want {
				return errResidencyPreview
			}
			return nil
		},
		RunE: input.run,
	}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return errResidencyPreview })
	flags := cmd.Flags()
	flags.StringArrayVar(&input.dir, "dir", nil, "Absolute directory containing the pack")
	flags.StringArrayVar(&input.id, "pack-id", nil, "Residency pack ID")
	flags.StringArrayVar(&input.digest, "expected-digest", nil, "Lowercase SHA-256 hex digest of the raw pack bytes")
	flags.StringArrayVar(&input.region, "region", nil, "Pack region (for example, SG)")
	flags.StringArrayVar(&input.modelRegion, "model-region", nil, "Upstream model region (for example, EU)")
	flags.StringArrayVar(&input.family, "family", nil, "Upstream model family (for example, openai)")
	flags.StringArrayVar(&input.previousDir, "previous-dir", nil, "Absolute directory containing the previous pack")
	flags.StringArrayVar(&input.previousDigest, "expected-previous-digest", nil, "Lowercase SHA-256 hex digest of the previous raw pack bytes")
	return cmd
}

func (f *residencyPreviewFlags) valid() bool {
	for _, values := range [][]string{f.dir, f.id, f.digest, f.region, f.modelRegion, f.family} {
		if len(values) != 1 {
			return false
		}
	}
	if !f.validPrevious() {
		return false
	}

	return packfile.ValidDirectory(f.dir[0]) &&
		packfile.ValidID(f.id[0]) && packfile.ValidDigest(f.digest[0]) &&
		residencyRegionRE.MatchString(f.region[0]) && residencyRegionRE.MatchString(f.modelRegion[0]) &&
		residencyFamilyRE.MatchString(f.family[0])
}

func (f *residencyPreviewFlags) validPrevious() bool {
	if len(f.previousDir) != len(f.previousDigest) || len(f.previousDir) > 1 {
		return false
	}
	return len(f.previousDir) == 0 ||
		(packfile.ValidDirectory(f.previousDir[0]) && packfile.ValidDigest(f.previousDigest[0]))
}

func (f *residencyPreviewFlags) run(cmd *cobra.Command, _ []string) error {
	if !f.valid() {
		return errResidencyPreview
	}
	current, err := f.evaluate(cmd, f.dir[0], f.digest[0])
	if err != nil {
		return errResidencyPreview
	}
	if len(f.previousDir) == 0 {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(current)
	}
	previous, err := f.evaluate(cmd, f.previousDir[0], f.previousDigest[0])
	if err != nil || (current.Digest != previous.Digest && current.PackVersion == previous.PackVersion) {
		return errResidencyPreview
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(residencyComparisonResult{
		residencyPreviewResult: current,
		Previous:               previous,
		DecisionChanged: current.Allowed != previous.Allowed || current.Reason != previous.Reason ||
			!slices.Equal(current.Violations, previous.Violations),
	})
}

func (f *residencyPreviewFlags) evaluate(cmd *cobra.Command, dir, digest string) (residencyPreviewResult, error) {
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return residencyPreviewResult{}, errResidencyPreview
	}
	pack, loadErr := policy.LoadMembership(root, f.id[0], policy.Region(f.region[0]), digest)
	closeErr := root.Close()
	if loadErr != nil || closeErr != nil {
		return residencyPreviewResult{}, errResidencyPreview
	}

	decision := pack.Evaluate(cmd.Context(), policy.EvalContext{
		ModelRegion:    policy.Region(f.modelRegion[0]),
		UpstreamFamily: f.family[0],
	}, nil)
	if decision.Violations == nil {
		decision.Violations = []string{}
	}
	return residencyPreviewResult{
		PackID:      pack.ID(),
		PackVersion: pack.Version(),
		Digest:      digest,
		Region:      pack.Region(),
		Allowed:     decision.Allowed,
		Reason:      decision.Reason,
		Violations:  decision.Violations,
		Offline:     true,
		Activated:   false,
	}, nil
}
