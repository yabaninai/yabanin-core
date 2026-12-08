package pricing

import (
	"testing"
	"time"
)

func TestProjectableReviewDeadlineTransitionWithUnprojectableFallback(t *testing.T) {
	projectable := regressionActiveModel(t)
	projectable.Provider, projectable.Model, projectable.Aliases = "nebius-token-factory", "transition-at-review-cutoff", nil
	projectable.VerifiedAt, projectable.EffectiveFrom = "2026-09-08", "2026-09-08"

	opus := regressionActiveModel(t)
	opus.Provider, opus.Model, opus.Aliases = "anthropic", "claude-3-opus-20240229", nil
	opus.VerifiedAt, opus.EffectiveFrom = "2020-01-01", "2020-01-01"
	opus.Rates = opus.Rates[:1:1]

	sibling := regressionActiveModel(t)
	sibling.VerifiedAt, sibling.EffectiveFrom = "2026-11-02", "2026-11-02"
	pack := sealRegressionPack(t, []RefModel{projectable, opus, sibling})

	cutoff := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	after := cutoff.Add(time.Nanosecond)
	warmNow := cutoff
	warm, err := serveCatalogFromPackAt(pack, warmNow)
	if err != nil {
		t.Fatalf("construct warm pricer: %v", err)
	}
	warm.now = func() time.Time { return warmNow }

	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() {
		SetDefaultFilePricer(oldFile)
		SetDefaultPricer(oldDefault)
	})
	SetDefaultPricer(staticPricer{})

	for _, instant := range []time.Time{cutoff, after} {
		warmNow = instant
		fresh, err := serveCatalogFromPackAt(pack, instant)
		if err != nil {
			t.Fatalf("construct fresh pricer at %s: %v", instant, err)
		}
		fresh.now = func() time.Time { return instant }

		for name, pricer := range map[string]*FilePricer{"held warm": warm, "fresh": fresh} {
			SetDefaultFilePricer(pricer)
			assertServingTransitionAt(t, name, instant, projectable, opus, sibling, instant.Equal(cutoff))
		}
	}
}

func assertServingTransitionAt(t *testing.T, name string, instant time.Time, projectable, opus, sibling RefModel, expectProjectable bool) {
	t.Helper()
	assertProjectableServingAt(t, name, projectable, expectProjectable)
	assertHistoricalFallbackAt(t, name, instant, opus)
	assertValidSiblingAt(t, name, instant, sibling)
}

func assertProjectableServingAt(t *testing.T, name string, projectable RefModel, expectProjectable bool) {
	t.Helper()
	projectedPrice, projected := DefaultLookup(projectable.Provider, projectable.Model)
	if expectProjectable {
		if !projected || projectedPrice.InputPerM != 0.14 || projectedPrice.OutputPerM != 0.28 {
			t.Errorf("%s at inclusive cutoff: projectable row = %+v, %v", name, projectedPrice, projected)
		}
	} else if projected {
		t.Errorf("%s after cutoff still served projectable row: %+v", name, projectedPrice)
	}
}

func assertHistoricalFallbackAt(t *testing.T, name string, instant time.Time, opus RefModel) {
	t.Helper()
	fallback, ok := DefaultLookup(opus.Provider, opus.Model)
	if !ok || fallback.InputPerM != 15 || fallback.OutputPerM != 75 {
		t.Errorf("%s at %s historical Opus fallback = %+v, %v", name, instant, fallback, ok)
	}
}

func assertValidSiblingAt(t *testing.T, name string, instant time.Time, sibling RefModel) {
	t.Helper()
	validSibling, ok := DefaultLookup(sibling.Provider, sibling.Model)
	if !ok || validSibling.InputPerM != 0.14 || validSibling.OutputPerM != 0.28 {
		t.Errorf("%s at %s still-valid sibling = %+v, %v", name, instant, validSibling, ok)
	}
}
