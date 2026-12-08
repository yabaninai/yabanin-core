package pricing

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDefaultCatalogExpiresInRunningProcess(t *testing.T) {
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	now := boundary.Add(-time.Nanosecond)
	p, err := loadBundledRefServeAt(now)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() { SetDefaultFilePricer(oldFile); SetDefaultPricer(oldDefault) })
	SetDefaultFilePricer(p)
	SetDefaultPricer(staticPricer{})
	for _, at := range []time.Time{now, boundary} {
		now = at
		price, ok := DefaultLookup("nebius-token-factory", "zai-org/GLM-5.2")
		if !ok || price.InputPerM != 1.4 {
			t.Fatalf("at %s got %+v, %v", at, price, ok)
		}
	}
	now = boundary.Add(time.Nanosecond)
	assertExpiredCatalogRefuses(t, p)
	SetDefaultFilePricer(oldFile)
	SetDefaultPricer(staticPricer{})
	if _, ok := DefaultLookup("anthropic", "claude-3-opus-20240229"); !ok {
		t.Fatal("fresh catalog lost historical fallback")
	}
}

func assertExpiredCatalogRefuses(t *testing.T, p *FilePricer) {
	t.Helper()
	if _, ok := p.Lookup("nebius-token-factory", "zai-org/GLM-5.2"); ok {
		t.Fatal("held catalog pricer served after expiry")
	}
	if _, ok := DefaultLookup("nebius-token-factory", "zai-org/GLM-5.2"); ok {
		t.Fatal("cached default served after expiry")
	}
	if _, ok := DefaultLookup("anthropic", "claude-3-opus-20240229"); !ok {
		t.Fatal("expired catalog disabled unrelated Anthropic historical fallback")
	}
	SetDefaultPricer(p)
	if _, ok := DefaultLookup("anthropic", "claude-3-opus-20240229"); !ok {
		t.Fatal("held default pricer disabled unrelated Anthropic historical fallback")
	}
	SetDefaultPricer(staticPricer{})
	SetDefaultFilePricer(&FilePricer{catalogUnavailable: true})
	if _, ok := DefaultLookup("anthropic", "claude-3-opus-20240229"); !ok {
		t.Fatal("unavailable catalog disabled unrelated Anthropic historical fallback")
	}
}

func TestExpiredCatalogedAnthropicEntrySuppressesFallback(t *testing.T) {
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	key := priceKey{provider: "anthropic", model: "claude-3-opus-20240229"}
	expired := &FilePricer{
		byKey:          map[priceKey]Price{key: {InputPerM: 15, OutputPerM: 75}},
		entryDeadlines: map[priceKey]time.Time{key: boundary},
		now:            func() time.Time { return boundary.Add(time.Nanosecond) },
	}
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() { SetDefaultFilePricer(oldFile); SetDefaultPricer(oldDefault) })
	SetDefaultFilePricer(expired)
	SetDefaultPricer(staticPricer{})
	if _, ok := DefaultLookup("anthropic", "claude-3-opus-20240229"); ok {
		t.Fatal("expired cataloged Anthropic entry fell back to historical price")
	}
}

func TestMixedDateSealedPackExpiredAnthropicRefusesBothHeldAndColdLoad(t *testing.T) {
	packBytes := buildMixedAnthropicSealedPack(t)
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	after := boundary.Add(time.Nanosecond)
	now := boundary
	held, err := serveCatalogFromPackAt(packBytes, now)
	if err != nil {
		t.Fatalf("held serveCatalogFromPackAt: %v", err)
	}
	held.now = func() time.Time { return now }
	cold, err := serveCatalogFromPackAt(packBytes, after)
	if err != nil {
		t.Fatalf("cold serveCatalogFromPackAt: %v", err)
	}
	cold.now = func() time.Time { return after }
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() { SetDefaultFilePricer(oldFile); SetDefaultPricer(oldDefault) })
	now = after
	assertAnthropicExpiredAndUnrelatedPreserved(t, "held", held)
	assertAnthropicExpiredAndUnrelatedPreserved(t, "cold", cold)
}

func buildMixedAnthropicSealedPack(t *testing.T) []byte {
	t.Helper()
	_, base, err := LoadRefPack(BundledRefPackJSON())
	if err != nil {
		t.Fatal(err)
	}
	var template RefModel
	for _, m := range base.Models {
		if m.Status == RefStatusActive {
			template = m
			break
		}
	}
	expiredAnthropic := template
	expiredAnthropic.Provider, expiredAnthropic.Model = "anthropic", "claude-3-opus-20240229"
	expiredAnthropic.Aliases = nil
	expiredAnthropic.EffectiveFrom, expiredAnthropic.VerifiedAt = "2026-09-08", "2026-09-08"
	freshOther := template
	freshOther.EffectiveFrom, freshOther.VerifiedAt = "2026-11-02", "2026-11-02"
	base.Models = []RefModel{expiredAnthropic, freshOther}
	sealed, err := SealCatalog(base)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	return mustBuildPack(t, raw, nil)
}

func assertAnthropicExpiredAndUnrelatedPreserved(t *testing.T, label string, pricer *FilePricer) {
	t.Helper()
	SetDefaultFilePricer(pricer)
	SetDefaultPricer(staticPricer{})
	if _, ok := DefaultLookup("anthropic", "claude-3-opus-20240229"); ok {
		t.Fatalf("%s pricer restored historical fallback for expired cataloged Anthropic entry", label)
	}
	if _, ok := DefaultLookup("anthropic", "claude-3-5-haiku-20241022"); !ok {
		t.Fatalf("%s pricer disabled unrelated uncataloged Anthropic fallback", label)
	}
}

func TestOperatorFileOverrideDoesNotExpireWithCatalog(t *testing.T) {
	oldFile, oldDefault := DefaultFilePricer(), loadDefaultPricer()
	t.Cleanup(func() { SetDefaultFilePricer(oldFile); SetDefaultPricer(oldDefault) })
	custom := &FilePricer{byKey: map[priceKey]Price{{provider: "operator", model: "model"}: {InputPerM: 42}}}
	SetDefaultFilePricer(custom)
	SetDefaultPricer(staticPricer{})
	price, ok := DefaultLookup("operator", "model")
	if !ok || price.InputPerM != 42 {
		t.Fatalf("operator price = %+v, %v", price, ok)
	}
}
