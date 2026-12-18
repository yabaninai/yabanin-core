package handlers

import (
	"context"
	"net/http"

	"github.com/reireirei/yabanin/internal/packpreview"
)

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
	if !packpreview.ValidSample(body.Sample) {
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

func (p *reviewedGuardPackPair) compareSample(ctx context.Context, sample string) (packpreview.Comparison, error) {
	current, err := packpreview.New(p.current.detectors)
	if err != nil {
		return packpreview.Comparison{}, err
	}
	previous, err := packpreview.New(p.previous.detectors)
	if err != nil {
		return packpreview.Comparison{}, err
	}
	return packpreview.Compare(ctx,
		packpreview.SignedPack{Coverage: p.current.coverage, Evaluator: current},
		packpreview.SignedPack{Coverage: p.previous.coverage, Evaluator: previous},
		sample)
}
