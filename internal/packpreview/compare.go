package packpreview

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/reireirei/yabanin/internal/packcoverage"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

// MaxSampleBytes bounds one signed comparison in both the CLI and admin API.
const MaxSampleBytes = 16 * 1024

// ValidSample preserves whitespace and measures the original UTF-8 bytes.
func ValidSample(sample string) bool {
	return sample != "" && len(sample) <= MaxSampleBytes && utf8.ValidString(sample) && !strings.ContainsRune(sample, 0)
}

// SignedPack pairs the verified identity and detector set from one load.
type SignedPack struct {
	Coverage  packcoverage.Report
	Evaluator *Evaluator
}

// SampleReport contains ordered matches from one signed revision.
type SampleReport struct {
	PackID         string  `json:"pack_id"`
	PackVersion    string  `json:"pack_version"`
	KeyID          string  `json:"key_id"`
	Digest         string  `json:"digest"`
	AtFindingLimit bool    `json:"at_finding_limit"`
	Matches        []Match `json:"matches"`
}

// Comparison compares only the reported matches when either side reaches its limit.
type Comparison struct {
	Current           SampleReport `json:"current"`
	Previous          SampleReport `json:"previous"`
	MatchesChanged    bool         `json:"matches_changed"`
	ComparisonAtLimit bool         `json:"comparison_at_limit"`
}

// Compare evaluates the same sample against two previously verified selections.
func Compare(ctx context.Context, current, previous SignedPack, sample string) (Comparison, error) {
	if !ValidSample(sample) {
		return Comparison{}, errPreview
	}
	now, err := current.evaluateSample(ctx, sample)
	if err != nil {
		return Comparison{}, err
	}
	before, err := previous.evaluateSample(ctx, sample)
	if err != nil {
		return Comparison{}, err
	}
	return Comparison{
		Current: now, Previous: before,
		MatchesChanged:    !slices.Equal(now.Matches, before.Matches),
		ComparisonAtLimit: now.AtFindingLimit || before.AtFindingLimit,
	}, nil
}

func (p SignedPack) evaluateSample(ctx context.Context, sample string) (SampleReport, error) {
	matches, err := p.Evaluator.Evaluate(ctx, sample)
	if err != nil {
		return SampleReport{}, err
	}
	return SampleReport{
		PackID: p.Coverage.PackID, PackVersion: p.Coverage.PackVersion,
		KeyID: p.Coverage.KeyID, Digest: p.Coverage.Digest,
		AtFindingLimit: len(matches) == guardhooks.MaxFindingsPerDetection,
		Matches:        matches,
	}, nil
}
