package handlers

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/reireirei/yabanin/internal/packpreview"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const maxGuardPackSampleBytes = 16 * 1024

type guardPackSampleReport struct {
	PackID         string              `json:"pack_id"`
	PackVersion    string              `json:"pack_version"`
	KeyID          string              `json:"key_id"`
	Digest         string              `json:"digest"`
	AtFindingLimit bool                `json:"at_finding_limit"`
	Matches        []packpreview.Match `json:"matches"`
}

type guardPackSampleComparison struct {
	Current           guardPackSampleReport `json:"current"`
	Previous          guardPackSampleReport `json:"previous"`
	MatchesChanged    bool                  `json:"matches_changed"`
	ComparisonAtLimit bool                  `json:"comparison_at_limit"`
}

func (g *GuardPackHandlers) handleCompareSample(w http.ResponseWriter, r *http.Request) {
	if g.unwired(w) {
		return
	}
	var body struct {
		GuardPackComparisonRequest
		Sample string `json:"sample"`
	}
	if !decodeStrictGuardPackBody(w, r, guardPackSimulateBodyLimit, &body) {
		return
	}
	if body.Sample == "" || len(body.Sample) > maxGuardPackSampleBytes || strings.ContainsRune(body.Sample, 0) {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "sample must be 1 to 16384 UTF-8 bytes without NUL"})
		return
	}
	pair := g.readSignedPair(w, body.GuardPackComparisonRequest)
	if pair == nil {
		return
	}
	comparison, err := pair.compareSample(r.Context(), body.Sample)
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: "guard pack comparison failed"})
		return
	}
	writeJSON(w, http.StatusOK, comparison)
}

func (p *reviewedGuardPackPair) compareSample(ctx context.Context, sample string) (guardPackSampleComparison, error) {
	current, err := p.current.evaluateSample(ctx, sample)
	if err != nil {
		return guardPackSampleComparison{}, err
	}
	previous, err := p.previous.evaluateSample(ctx, sample)
	if err != nil {
		return guardPackSampleComparison{}, err
	}
	return guardPackSampleComparison{
		Current: current, Previous: previous,
		MatchesChanged:    !slices.Equal(current.Matches, previous.Matches),
		ComparisonAtLimit: current.AtFindingLimit || previous.AtFindingLimit,
	}, nil
}

func (p *reviewedGuardPack) evaluateSample(ctx context.Context, sample string) (guardPackSampleReport, error) {
	evaluator, err := packpreview.New(p.detectors)
	if err != nil {
		return guardPackSampleReport{}, err
	}
	matches, err := evaluator.Evaluate(ctx, sample)
	if err != nil {
		return guardPackSampleReport{}, err
	}
	return guardPackSampleReport{
		PackID: p.coverage.PackID, PackVersion: p.coverage.PackVersion,
		KeyID: p.coverage.KeyID, Digest: p.coverage.Digest,
		AtFindingLimit: len(matches) == guardhooks.MaxFindingsPerDetection,
		Matches:        matches,
	}, nil
}
