package trcli

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"maps"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/spf13/cobra"
)

const verticalSampleLimit = 16 << 10

var errVerticalPreview = errors.New("vertical preview: invalid input or evaluation failed")

type verticalPreviewFlags struct {
	dir, id, region, digest     []string
	previousDir, previousDigest []string
}

type verticalPreviewResult struct {
	prompt, model string
	program       bool
	counts        map[string]int
	PackID        string            `json:"pack_id"`
	PackVersion   string            `json:"pack_version"`
	Digest        string            `json:"digest"`
	Region        policy.Region     `json:"region"`
	Denied        bool              `json:"denied"`
	Reason        string            `json:"reason"`
	Metadata      map[string]string `json:"metadata"`
	Offline       bool              `json:"offline"`
	Activated     bool              `json:"activated"`
}

type verticalComparisonResult struct {
	verticalPreviewResult
	Previous        verticalPreviewResult `json:"previous"`
	DecisionChanged bool                  `json:"decision_changed"`
	PromptChanged   *bool                 `json:"prompt_changed,omitempty"`
	ModelChanged    *bool                 `json:"model_changed,omitempty"`
}

func evaluateVerticalCmd() *cobra.Command {
	var input verticalPreviewFlags
	cmd := &cobra.Command{
		Use:   "vertical",
		Short: "Preview a pinned vertical chat transform offline without activation",
		Long: `Read one synthetic UTF-8 JSON object from stdin (at most 16384 bytes).
Supply a non-empty prompt and an optional system_prompt, both strings.
Use each flag once. To compare revisions of the same pack, supply both
--previous-dir and --expected-previous-digest. Each profile is verified
before reading stdin. Both allow and deny exit successfully. Inspect denied,
reason and metadata in the JSON result. This preview does not check residency.`,
		SilenceUsage: true,
		Args:         input.validate,
		RunE:         input.run,
	}
	cmd.SetFlagErrorFunc(func(*cobra.Command, error) error { return errVerticalPreview })
	flags := cmd.Flags()
	flags.StringArrayVar(&input.dir, "dir", nil, "Absolute directory containing the profile")
	flags.StringArrayVar(&input.id, "pack-id", nil, "Vertical pack ID")
	flags.StringArrayVar(&input.region, "region", nil, "Profile region (for example, US or GLOBAL)")
	flags.StringArrayVar(&input.digest, "expected-digest", nil, "Lowercase SHA-256 hex digest of the raw profile bytes")
	flags.StringArrayVar(&input.previousDir, "previous-dir", nil, "Absolute directory containing the previous profile")
	flags.StringArrayVar(&input.previousDigest, "expected-previous-digest", nil, "Lowercase SHA-256 hex digest of the previous raw profile bytes")
	return cmd
}

func (f *verticalPreviewFlags) validate(cmd *cobra.Command, args []string) error {
	for _, values := range [][]string{f.dir, f.id, f.region, f.digest} {
		if len(values) != 1 {
			return errVerticalPreview
		}
	}
	if len(f.previousDir) > 1 || len(f.previousDir) != len(f.previousDigest) {
		return errVerticalPreview
	}
	if len(args) != 0 || cmd.Flags().NFlag() != 4+2*len(f.previousDir) {
		return errVerticalPreview
	}
	return nil
}

func (f *verticalPreviewFlags) load() (*profile.Pack, *profile.Pack, error) {
	region := policy.Region(f.region[0])
	current, err := profile.Load(f.dir[0], f.id[0], region, f.digest[0])
	if err != nil {
		return nil, nil, errVerticalPreview
	}
	if len(f.previousDir) == 0 {
		return current, nil, nil
	}
	previous, err := profile.Load(f.previousDir[0], f.id[0], region, f.previousDigest[0])
	if err != nil || (current.Version() == previous.Version() && f.digest[0] != f.previousDigest[0]) {
		return nil, nil, errVerticalPreview
	}
	return current, previous, nil
}

func readVerticalSample(in io.Reader) (verticals.Request, error) {
	data, err := io.ReadAll(io.LimitReader(in, verticalSampleLimit+1))
	if err != nil || len(data) > verticalSampleLimit {
		return verticals.Request{}, errVerticalPreview
	}
	var sample struct {
		Prompt       string  `json:"prompt"`
		SystemPrompt *string `json:"system_prompt"`
	}
	// Omission keeps the empty string. An explicit null clears the pointer.
	sample.SystemPrompt = new(string)
	if err := jsonv2.Unmarshal(data, &sample, jsonv2.RejectUnknownMembers(true)); err != nil ||
		sample.Prompt == "" || sample.SystemPrompt == nil {
		return verticals.Request{}, errVerticalPreview
	}
	return verticals.Request{Prompt: sample.Prompt, SystemPrompt: *sample.SystemPrompt}, nil
}

func previewVertical(ctx context.Context, pack *profile.Pack, digest string, sample verticals.Request) (verticalPreviewResult, error) {
	sample.Metadata = make(map[string]string)
	prog, programErr := pack.Program()
	isProgram := programErr == nil
	var response verticals.Response
	var counts map[string]int
	var err error
	if isProgram {
		response, counts, err = prog.TransformWithCounts(ctx, sample)
	} else {
		_, response, err = pack.Transform(ctx, sample)
	}
	if isProgram && err != nil && response.DenyReason == "" {
		return verticalPreviewResult{}, errors.New("vertical preview: program execution failed")
	}
	if err != nil && (!response.Deny || errors.Is(err, profile.ErrUnavailable)) {
		return verticalPreviewResult{}, errVerticalPreview
	}
	return verticalPreviewResult{
		prompt: response.Prompt, model: response.Model, program: isProgram, counts: counts,
		PackID: pack.ID(), PackVersion: pack.Version(), Digest: digest, Region: pack.Region(),
		Denied: response.Deny, Reason: response.DenyReason, Metadata: response.Metadata,
		Offline: true, Activated: false,
	}, nil
}

func (f *verticalPreviewFlags) run(cmd *cobra.Command, _ []string) error {
	current, previous, err := f.load()
	if err != nil {
		return err
	}
	return f.preview(cmd, current, previous)
}

func (f *verticalPreviewFlags) preview(cmd *cobra.Command, current, previous *profile.Pack) error {
	sample, err := readVerticalSample(cmd.InOrStdin())
	if err != nil {
		return err
	}
	result, err := previewVertical(cmd.Context(), current, f.digest[0], sample)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(cmd.OutOrStdout())
	if previous == nil {
		return enc.Encode(result)
	}
	prior, err := previewVertical(cmd.Context(), previous, f.previousDigest[0], sample)
	if err != nil {
		return err
	}
	return enc.Encode(compareVertical(result, prior))
}

type decisionFacts struct {
	Denied        bool           `json:"denied"`
	ReasonClass   string         `json:"reason_class"`
	FindingCounts map[string]int `json:"finding_counts"`
}

func (r verticalPreviewResult) facts() decisionFacts {
	reason := "allowed"
	if r.Denied {
		reason = "policy_denial"
	}
	return decisionFacts{r.Denied, reason, r.counts}
}

type programComparison struct {
	decisionFacts
	Previous        decisionFacts `json:"previous"`
	DecisionChanged bool          `json:"decision_changed"`
	PromptChanged   bool          `json:"prompt_changed"`
	ModelChanged    bool          `json:"model_changed"`
}

func compareVertical(result, prior verticalPreviewResult) any {
	if result.program || prior.program {
		prompt, model := result.prompt != prior.prompt, result.model != prior.model
		changed := prompt || model || verticalDecisionChanged(result, prior) || !maps.Equal(result.counts, prior.counts)
		return programComparison{result.facts(), prior.facts(), changed, prompt, model}
	}
	return verticalComparisonResult{
		verticalPreviewResult: result,
		Previous:              prior,
		DecisionChanged:       verticalDecisionChanged(result, prior),
	}
}

func verticalDecisionChanged(result, prior verticalPreviewResult) bool {
	return result.Denied != prior.Denied || result.Reason != prior.Reason || !maps.Equal(result.Metadata, prior.Metadata)
}
