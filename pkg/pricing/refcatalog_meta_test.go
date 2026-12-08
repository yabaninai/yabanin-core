package pricing

import (
	"encoding/json"
	"testing"
	"time"
)

// Promotion rejects an empty projection; the bundled default retains refusals.

// TestBundledRefPackJSONIsLoadableCopy pins that the exposed bytes are the
// committed pack (pass every load check) and that mutating the returned
// slice cannot corrupt the embedded original.
func TestBundledRefPackJSONIsLoadableCopy(t *testing.T) {
	b := BundledRefPackJSON()
	if len(b) == 0 {
		t.Fatal("BundledRefPackJSON returned no bytes")
	}
	pack, cat, err := LoadRefPack(b)
	if err != nil {
		t.Fatalf("embedded pack must load: %v", err)
	}
	if pack.CatalogDigest != cat.Digest {
		t.Fatalf("catalog digest mismatch in exposed pack")
	}
	// Mutation isolation.
	b[0] ^= 0xFF
	if _, _, err := LoadRefPack(BundledRefPackJSON()); err != nil {
		t.Fatalf("embedded original was mutated through the copy: %v", err)
	}
}

func TestCatalogConstructorsShareBoundaryProjection(t *testing.T) {
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	pack := BundledRefPackJSON()
	for _, at := range []time.Time{boundary, boundary.Add(time.Nanosecond)} {
		t.Run(at.Format(time.RFC3339Nano), func(t *testing.T) { assertCatalogConstructorBoundary(t, pack, at, boundary) })
	}
	operator, err := NewFilePricer(PriceFile{Source: "operator", Date: "2027-12-07", Currency: "USD", Units: "per_1m_tokens", Models: []PriceFileModel{{Provider: "nebius-token-factory", Model: "DeepSeek-V4-Flash", Input: 0.14, Output: 0.28}}}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	operator.now = func() time.Time { return boundary.Add(time.Nanosecond) }
	if price, ok := operator.Lookup("nebius-token-factory", "DeepSeek-V4-Flash"); !ok || price.InputPerM != 0.14 {
		t.Fatalf("external PriceFile unexpectedly expired: %+v, %v", price, ok)
	}
}

func assertCatalogConstructorBoundary(t *testing.T, pack []byte, at, boundary time.Time) {
	t.Helper()
	canonical, bundledErr := loadBundledRefServeAt(at)
	fromPack, packErr := serveCatalogFromPackAt(pack, at)
	projection, projectionErr := projectionFromPackAt(pack, at)
	if at.After(boundary) {
		assertBundledRefusal(t, canonical, bundledErr)
		assertConstructorErrors(t, packErr, projectionErr)
		return
	}
	if bundledErr != nil || packErr != nil || projectionErr != nil {
		t.Fatalf("boundary constructors: bundled=%v pack=%v projection=%v", bundledErr, packErr, projectionErr)
	}
	if canonical == nil || fromPack == nil {
		t.Fatal("boundary constructors returned a nil pricer")
	}
	for _, p := range []*FilePricer{canonical, fromPack} {
		assertCatalogProjectionLookup(t, p, projection, at.Equal(boundary))
	}
}

func assertBundledRefusal(t *testing.T, p *FilePricer, err error) {
	t.Helper()
	if err != nil || p == nil || !p.entryExpired("nebius-token-factory", "DeepSeek-V4-Flash") {
		t.Fatalf("bundled refusal pricer: %v", err)
	}
}

func assertConstructorErrors(t *testing.T, packErr, projectionErr error) {
	t.Helper()
	if packErr == nil {
		t.Fatal("pack constructor accepted expired snapshot")
	}
	if projectionErr == nil {
		t.Fatal("projection accepted expired snapshot")
	}
}

func assertCatalogProjectionLookup(t *testing.T, p *FilePricer, projection PriceFile, atBoundary bool) {
	t.Helper()
	for _, model := range []string{"deepseek-ai/DeepSeek-V4-Flash-0731", "DeepSeek-V4-Flash"} {
		price, ok := p.Lookup("nebius-token-factory", model)
		_, projected := projectionModel(projection, "nebius-token-factory", model)
		if ok != projected {
			t.Fatalf("%s lookup available=%v projection available=%v", model, ok, projected)
		}
		if atBoundary && (!ok || price.InputPerM != 0.14) {
			t.Fatalf("boundary price = %+v, %v", price, ok)
		}
		if !atBoundary && ok {
			t.Fatalf("%s served after review deadline", model)
		}
	}
}

func TestMixedActiveDatePackEnforcesPerEntryDeadlines(t *testing.T) {
	_, catalog, err := LoadRefPack(BundledRefPackJSON())
	if err != nil {
		t.Fatal(err)
	}
	var earlierModel, laterModel RefModel
	foundEarlier, foundLater := false, false
	for i := range catalog.Models {
		if catalog.Models[i].Status != RefStatusActive {
			continue
		}
		if !foundLater {
			catalog.Models[i].VerifiedAt = "2026-11-02"
			laterModel = catalog.Models[i]
			foundLater = true
		} else if !foundEarlier {
			earlierModel = catalog.Models[i]
			foundEarlier = true
		}
	}
	if !foundEarlier || !foundLater {
		t.Fatal("expected at least two active entries in bundled catalog")
	}
	assertMixedDateDeadlines(t, catalog, earlierModel, laterModel)
}

func assertMixedDateDeadlines(t *testing.T, catalog Catalog, earlier, later RefModel) {
	t.Helper()
	earlierCutoff := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	laterCutoff := time.Date(2028, 1, 31, 0, 0, 0, 0, time.UTC)
	now := earlierCutoff
	_, pricer, err := buildCatalogServe(catalog, now)
	if err != nil {
		t.Fatalf("mixed active dates must load: %v", err)
	}
	pricer.now = func() time.Time { return now }
	if _, ok := pricer.Lookup(earlier.Provider, earlier.Model); !ok {
		t.Fatal("earlier entry missing at inclusive boundary")
	}
	if _, ok := pricer.Lookup(later.Provider, later.Model); !ok {
		t.Fatal("later entry missing before its deadline")
	}
	now = earlierCutoff.Add(time.Nanosecond)
	if _, ok := pricer.Lookup(earlier.Provider, earlier.Model); ok {
		t.Fatal("earlier entry outlived its own deadline")
	}
	if _, ok := pricer.Lookup(later.Provider, later.Model); !ok {
		t.Fatal("later entry expired prematurely")
	}
	now = laterCutoff.Add(time.Nanosecond)
	if _, ok := pricer.Lookup(later.Provider, later.Model); ok {
		t.Fatal("later entry outlived its own deadline")
	}
}

func TestSealedPackStructuredKeysPreventColonAndFutureDeadlineCollision(t *testing.T) {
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
	served := template
	served.Provider, served.Model, served.Aliases = "a", "b:c", []string{"b:d"}
	served.EffectiveFrom, served.VerifiedAt = "2026-09-08", "2026-09-08"
	future := template
	future.Provider, future.Model, future.Aliases = "a:b", "c", []string{"d"}
	future.EffectiveFrom, future.VerifiedAt = "2027-12-08", "2026-11-02"
	assertSealedPackCollisionExpiry(t, base, served, future)
}

func assertSealedPackCollisionExpiry(t *testing.T, base Catalog, served, future RefModel) {
	t.Helper()
	base.Models = []RefModel{served, future}
	sealed, err := SealCatalog(base)
	if err != nil {
		t.Fatal(err)
	}
	rawCatalog, err := json.Marshal(sealed)
	if err != nil {
		t.Fatal(err)
	}
	packBytes := mustBuildPack(t, rawCatalog, nil)
	boundary := time.Date(2027, 12, 7, 0, 0, 0, 0, time.UTC)
	now := boundary
	pricer, err := serveCatalogFromPackAt(packBytes, now)
	if err != nil {
		t.Fatalf("serveCatalogFromPackAt: %v", err)
	}
	pricer.now = func() time.Time { return now }
	if _, ok := pricer.Lookup("a", "b:c"); !ok {
		t.Fatal("served canonical key missing at inclusive boundary")
	}
	if _, ok := pricer.Lookup("a", "b:d"); !ok {
		t.Fatal("served alias key missing at inclusive boundary")
	}
	now = boundary.Add(time.Nanosecond)
	if _, ok := pricer.Lookup("a", "b:c"); ok {
		t.Fatal("future colliding entry extended served canonical deadline")
	}
	if _, ok := pricer.Lookup("a", "b:d"); ok {
		t.Fatal("future colliding entry extended served alias deadline")
	}
}

func projectionModel(pf PriceFile, provider, model string) (PriceFileModel, bool) {
	for _, m := range pf.Models {
		if m.Provider == provider && m.Model == model {
			return m, true
		}
	}
	return PriceFileModel{}, false
}

// TestServeCatalogFromPackMatchesBundledServe pins that seating a pricer
// from the embedded pack bytes produces the identical citation (version,
// generated_at, digest) as the canonical LoadBundledRefServe path.
func TestServeCatalogFromPackMatchesBundledServe(t *testing.T) {
	bundled, err := LoadBundledRefServe()
	if err != nil {
		t.Fatalf("LoadBundledRefServe: %v", err)
	}
	fromPack, err := ServeCatalogFromPack(BundledRefPackJSON())
	if err != nil {
		t.Fatalf("ServeCatalogFromPack: %v", err)
	}
	want, okW := bundled.CatalogProvenance()
	got, okG := fromPack.CatalogProvenance()
	if !okW || !okG {
		t.Fatalf("catalog citations missing: bundled ok=%v, from-pack ok=%v", okW, okG)
	}
	if want != got {
		t.Fatalf("citation drift: bundled %+v, from-pack %+v", want, got)
	}
}

// TestServeCatalogFromPackRefusesGarbage pins the fail-closed path: pack
// bytes that do not pass LoadRefPack must not produce a pricer.
func TestServeCatalogFromPackRefusesGarbage(t *testing.T) {
	if _, err := ServeCatalogFromPack([]byte("not a pack")); err == nil {
		t.Fatal("garbage bytes must be refused")
	}
	if _, err := ServeCatalogFromPack(nil); err == nil {
		t.Fatal("nil bytes must be refused")
	}
}

// TestProjectionFromPackMatchesServeCatalogFromPack pins the promotion
// planning contract: the PriceFile the durable promotion plans against is
// byte-for-byte the projection a pack-seated pricer serves. If the serving
// gates ever drift from the planner projection, the materialized table
// would diverge from served prices — this flips.
func TestProjectionFromPackMatchesServeCatalogFromPack(t *testing.T) {
	pf, err := ProjectionFromPack(BundledRefPackJSON())
	if err != nil {
		t.Fatalf("ProjectionFromPack: %v", err)
	}
	served, err := ServeCatalogFromPack(BundledRefPackJSON())
	if err != nil {
		t.Fatalf("ServeCatalogFromPack: %v", err)
	}
	servedFile := served.File()
	if pf.Source != servedFile.Source || pf.Date != servedFile.Date {
		t.Fatalf("projection metadata drift: source %q/%q date %q/%q",
			pf.Source, servedFile.Source, pf.Date, servedFile.Date)
	}
	if len(pf.Models) != len(servedFile.Models) || len(pf.Models) == 0 {
		t.Fatalf("projection size drift: %d vs %d", len(pf.Models), len(servedFile.Models))
	}
	for i := range pf.Models {
		if pf.Models[i] != servedFile.Models[i] {
			t.Fatalf("projection entry %d drift: %+v vs %+v", i, pf.Models[i], servedFile.Models[i])
		}
	}
}

// TestProjectionFromPackRefusesGarbage pins the same fail-closed path as
// the pricer builder: no valid projection from invalid bytes.
func TestProjectionFromPackRefusesGarbage(t *testing.T) {
	if _, err := ProjectionFromPack([]byte("not a pack")); err == nil {
		t.Fatal("garbage bytes must be refused")
	}
	if _, err := ProjectionFromPack(nil); err == nil {
		t.Fatal("nil bytes must be refused")
	}
}
