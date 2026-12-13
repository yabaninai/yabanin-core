package pricing

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func sealRegressionPack(t *testing.T, models []RefModel) []byte {
	t.Helper()
	_, cat, err := LoadRefPack(BundledRefPackJSON())
	if err != nil {
		t.Fatal(err)
	}
	cat.Models = models
	cat, err = SealCatalog(cat)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}
	return mustBuildPack(t, raw, nil)
}

func regressionActiveModel(t *testing.T) RefModel {
	t.Helper()
	_, cat, err := LoadRefPack(BundledRefPackJSON())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range cat.Models {
		if m.Status == RefStatusActive {
			return m
		}
	}
	t.Fatal("no active fixture model")
	return RefModel{}
}

func TestNeverServableAndExpiredFallbackSealedPack(t *testing.T) {
	fresh := regressionActiveModel(t)
	never := fresh
	never.Provider, never.Model, never.Aliases = "anthropic", "claude-3-5-haiku-20241022", nil
	never.VerifiedAt, never.EffectiveFrom = "2026-09-08", "2026-09-08"
	never.Sources = append([]RefSource(nil), fresh.Sources...)
	for i := range never.Sources {
		never.Sources[i].VerifiedAt = ""
	}
	expired := fresh
	expired.Provider, expired.Model, expired.Aliases = "anthropic", "claude-3-opus-20240229", nil
	expired.VerifiedAt, expired.EffectiveFrom = "2026-09-08", "2026-09-08"
	fresh.VerifiedAt, fresh.EffectiveFrom = "2026-11-02", "2026-11-02"
	pack := sealRegressionPack(t, []RefModel{never, expired, fresh})
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	now := boundary
	held, err := serveCatalogFromPackAt(pack, now)
	if err != nil {
		t.Fatal(err)
	}
	held.now = func() time.Time { return now }
	now = boundary.Add(time.Nanosecond)
	cold, err := serveCatalogFromPackAt(pack, now)
	if err != nil {
		t.Fatal(err)
	}
	cold.now = func() time.Time { return now }
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() { SetDefaultFilePricer(oldFile); SetDefaultPricer(oldDefault) })
	for name, p := range map[string]*FilePricer{"warm": held, "cold": cold} {
		t.Run(name, func(t *testing.T) {
			SetDefaultFilePricer(p)
			SetDefaultPricer(staticPricer{})
			if price, ok := DefaultLookup(never.Provider, never.Model); !ok || price.InputPerM != 0.8 {
				t.Fatalf("never serveable fallback: %+v %v", price, ok)
			}
			if _, ok := DefaultLookup(expired.Provider, expired.Model); ok {
				t.Fatal("expired entry fell back")
			}
			if _, ok := p.Lookup(fresh.Provider, fresh.Model); !ok {
				t.Fatal("fresh row missing")
			}
		})
	}
}

func doubledRates(m RefModel) RefModel {
	m.Rates = append([]RefRate(nil), m.Rates...)
	for i := range m.Rates {
		if m.Rates[i].Amount != nil {
			v := *m.Rates[i].Amount * 2
			m.Rates[i].Amount = &v
			m.Rates[i].Evidence = nil
		}
	}
	return m
}

func assertTuplePrices(t *testing.T, p *FilePricer, a, b RefModel) {
	t.Helper()
	pa, oka := p.Lookup(a.Provider, a.Model)
	pb, okb := p.Lookup(b.Provider, b.Model)
	if !oka || !okb || pa.InputPerM != 0.14 || pa.OutputPerM != 0.28 || pb.InputPerM != 0.28 || pb.OutputPerM != 0.56 {
		t.Fatalf("tuple prices: %+v %v %+v %v", pa, oka, pb, okb)
	}
}

func TestColonTuplesSealedProjectionAndDeadlines(t *testing.T) {
	a := regressionActiveModel(t)
	b := a
	a.Provider, a.Model, a.Aliases = "provider:", "model", nil
	b.Provider, b.Model, b.Aliases = "provider", ":model", nil
	a.VerifiedAt, b.VerifiedAt = "2026-09-08", "2026-11-02"
	a.EffectiveFrom, b.EffectiveFrom = "2026-07-01", "2026-07-01"
	b = doubledRates(b)
	pack := sealRegressionPack(t, []RefModel{a, b})
	now := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	p, err := serveCatalogFromPackAt(pack, now)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	assertTuplePrices(t, p, a, b)
	now = now.Add(time.Nanosecond)
	if _, ok := p.Lookup(a.Provider, a.Model); ok {
		t.Fatal("first tuple did not expire")
	}
	if p, ok := p.Lookup(b.Provider, b.Model); !ok || p.InputPerM != 0.28 {
		t.Fatalf("second tuple lost: %+v %v", p, ok)
	}
	cold, err := serveCatalogFromPackAt(pack, now)
	if err != nil {
		t.Fatal(err)
	}
	cold.now = func() time.Time { return now }
	if _, ok := cold.Lookup(a.Provider, a.Model); ok {
		t.Fatal("cold first tuple served")
	}
	if price, ok := cold.Lookup(b.Provider, b.Model); !ok || price.OutputPerM != 0.56 {
		t.Fatalf("cold second tuple: %+v %v", price, ok)
	}
	now = time.Date(2028, 2, 1, 0, 0, 0, 1, time.UTC)
	if _, ok := p.Lookup(b.Provider, b.Model); ok {
		t.Fatal("second tuple did not expire")
	}
}

func TestValidatePriceFileTupleIdentity(t *testing.T) {
	pf := PriceFile{Source: "fixture", Date: "2026-01-01", Currency: "USD", Units: "per_1m_tokens", Models: []PriceFileModel{
		{Provider: "provider:", Model: "model", Input: 1, Output: 2},
		{Provider: "provider", Model: ":model", Input: 3, Output: 4},
	}}
	if err := ValidatePriceFile(pf); err != nil {
		t.Fatal(err)
	}
	pf.Models = append(pf.Models, pf.Models[0])
	if err := ValidatePriceFile(pf); err == nil {
		t.Fatal("duplicate tuple accepted")
	}
}

// These serial fixtures replace the embedded bytes and the lazily derived
// refusal set together. Each pack starts cold, including the restored one.
func useRegressionPack(t *testing.T, pack []byte) {
	t.Helper()
	old := bundledRefPackBytes
	install := func(data []byte) {
		bundledRefPackBytes = data
		catalogRefusalKeys = nil
		catalogRefusalOnce = sync.Once{}
	}
	t.Cleanup(func() { install(old) })
	install(pack)
}

func TestDefaultBundledAllExpiredRefusesHistoricalFallback(t *testing.T) {
	t.Run("expired pack", checkExpiredBundledFallback)
	if !catalogRefused("nebius-token-factory", auditRetiredName) {
		t.Fatal("restoring the bundled pack lost its retired model refusal")
	}
}

func checkExpiredBundledFallback(t *testing.T) {
	t.Helper()
	m := regressionActiveModel(t)
	m.Provider, m.Model, m.Aliases = "anthropic", "claude-3-opus-20240229", []string{"claude-3-5-sonnet-latest"}
	m.VerifiedAt, m.EffectiveFrom = "2020-01-01", "2020-01-01"
	pack := sealRegressionPack(t, []RefModel{m})
	boundary := time.Date(2021, 3, 31, 0, 0, 0, 0, time.UTC)
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() {
		SetDefaultFilePricer(oldFile)
		SetDefaultPricer(oldDefault)
		resetFilePricerOnce()
	})
	useRegressionPack(t, pack)
	if catalogRefused("nebius-token-factory", auditRetiredName) {
		t.Fatal("temporary pack retained the original refusal cache")
	}
	held, err := loadBundledRefServeAt(boundary)
	if err != nil {
		t.Fatal(err)
	}
	held.now = time.Now
	SetDefaultPricer(staticPricer{})
	SetDefaultFilePricer(held)
	assertExpiredDefault(t, m)
	SetDefaultFilePricer(nil)
	resetFilePricerOnce()
	assertExpiredDefault(t, m)
	if _, err := projectionFromPackAt(pack, time.Now()); err == nil {
		t.Fatal("empty promotion accepted")
	}
	if _, err := serveCatalogFromPackAt(pack, time.Now()); err == nil {
		t.Fatal("empty pack promotion pricer accepted")
	}
}

func assertExpiredDefault(t *testing.T, m RefModel) {
	t.Helper()
	for _, model := range append([]string{m.Model}, m.Aliases...) {
		if p, ok := DefaultLookup(m.Provider, model); ok {
			t.Fatalf("expired %s: %+v", model, p)
		}
	}
	if p, ok := DefaultLookup("anthropic", "claude-3-5-haiku-20241022"); !ok || p.InputPerM != 0.8 {
		t.Fatalf("unrelated fallback: %+v %v", p, ok)
	}
}

func assertFallbackAndSiblingPrices(t *testing.T, label string, at time.Time, pricer *FilePricer, bad, fresh RefModel) {
	t.Helper()
	if p, ok := DefaultLookup(bad.Provider, bad.Model); !ok || p.InputPerM != 15 || p.OutputPerM != 75 {
		t.Errorf("%s historical Opus fallback at %s: %+v %v", label, at, p, ok)
	}
	if p, ok := pricer.Lookup(fresh.Provider, fresh.Model); !ok || p.InputPerM != 0.14 || p.OutputPerM != 0.28 {
		t.Errorf("%s fresh sibling at %s: %+v %v", label, at, p, ok)
	}
}

func coldRegressionPricerAt(t *testing.T, pack []byte, at time.Time) *FilePricer {
	t.Helper()
	cold, err := serveCatalogFromPackAt(pack, at)
	if err != nil {
		t.Fatalf("cold initialization at %s: %v", at, err)
	}
	cold.now = func() time.Time { return at }
	return cold
}

func TestExpiredUnprojectableDoesNotSuppressFallback(t *testing.T) {
	bad := regressionActiveModel(t)
	bad.Provider, bad.Model, bad.Aliases = "anthropic", "claude-3-opus-20240229", nil
	bad.VerifiedAt, bad.EffectiveFrom = "2020-01-01", "2020-01-01"
	bad.Rates = bad.Rates[:1:1]
	fresh := regressionActiveModel(t)
	fresh.VerifiedAt, fresh.EffectiveFrom = "2026-11-02", "2026-11-02"
	pack := sealRegressionPack(t, []RefModel{bad, fresh})
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	before, after := boundary.Add(-time.Nanosecond), boundary.Add(time.Nanosecond)
	assertCatalogCutoffInstants(t, before, boundary, after)
	warm, err := serveCatalogFromPackAt(pack, before)
	if err != nil {
		t.Fatal(err)
	}
	now := before
	warm.now = func() time.Time { return now }
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() { SetDefaultFilePricer(oldFile); SetDefaultPricer(oldDefault) })
	SetDefaultPricer(staticPricer{})
	for _, at := range []time.Time{before, after} {
		now = at
		cold := coldRegressionPricerAt(t, pack, at)
		for label, pricer := range map[string]*FilePricer{"warm": warm, "cold": cold} {
			SetDefaultFilePricer(pricer)
			assertFallbackAndSiblingPrices(t, label, at, pricer, bad, fresh)
		}
	}
}

func assertCatalogCutoffInstants(t *testing.T, before, boundary, after time.Time) {
	t.Helper()
	if !after.After(boundary) || !boundary.After(before) {
		t.Fatal("fixed instants do not straddle the catalog cutoff")
	}
}

func TestBundledBadOrUnprojectablePackStillFails(t *testing.T) {
	bad := regressionActiveModel(t)
	bad.Provider, bad.Model, bad.Aliases = "anthropic", "claude-3-opus-20240229", nil
	bad.VerifiedAt, bad.EffectiveFrom = "2020-01-01", "2020-01-01"
	bad.Rates = bad.Rates[:1:1]
	pack := sealRegressionPack(t, []RefModel{bad})
	for _, data := range [][]byte{nil, []byte("broken"), pack} {
		useRegressionPack(t, data)
		if _, err := loadBundledRefServeAt(time.Now()); err == nil {
			t.Fatal("invalid or never-projectable pack accepted")
		}
	}
}
