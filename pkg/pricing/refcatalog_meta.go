package pricing

import (
	"bytes"
	"fmt"
	"time"
)

// Process-boundary metadata for the rates
// catalog surfaces (GET /api/rates/catalog, POST /api/rates/promote).
//
// The admin handler layer must not reach into package-private state, and the
// serving-flip machinery (catalogServeSource / projectServeable / the catalog
// citation) lives in refserve.go as unexported functions. This file is the
// same-package shim that exposes exactly two capabilities:
//
//   - BundledRefPackJSON: the committed reference pack bytes — the chain
//     anchor every promotion verifies against;
//   - ServeCatalogFromPack: build a serving pricer from arbitrary pack
//     bytes, with byte-for-byte the same serveability gates as
//     LoadBundledRefServe;
//   - ProjectionFromPack: the serveable PriceFile a pack seats, without
//     building a pricer — the planning input for the durable promotion's
//     models_pricing materialization.
//
// Pack serving and projection reject empty projections, including for promotion.

// BundledRefPackJSON returns a copy of the embedded committed reference pack
// bytes. Callers may treat the result as read-only input: mutations of the
// returned slice cannot reach the embedded original.
func BundledRefPackJSON() []byte {
	return bytes.Clone(bundledRefPackBytes)
}

// ServeCatalogFromPack loads pack bytes, projects the serveable catalog
// entries at process time, and wraps them in a FilePricer citing the catalog
// label. Unlike the bundled default's expired-key refusal pricer, this rejects
// an empty projection. It is
// the supported way to seat a different pack as the process pricer
// (SetDefaultFilePricer callers, e.g. the rates-catalog promotion handler).
func ServeCatalogFromPack(packJSON []byte) (*FilePricer, error) {
	return serveCatalogFromPackAt(packJSON, time.Now().UTC())
}

// ServeCatalogFromPackAt serves a pack using the supplied projection time.
func ServeCatalogFromPackAt(packJSON []byte, now time.Time) (*FilePricer, error) {
	return serveCatalogFromPackAt(packJSON, now)
}

func serveCatalogFromPackAt(packJSON []byte, now time.Time) (*FilePricer, error) {
	_, cat, err := LoadRefPack(packJSON)
	if err != nil {
		return nil, fmt.Errorf("reference pack: %w", err)
	}
	_, p, err := buildCatalogServe(cat, now)
	if err != nil {
		return nil, err
	}
	return p, nil
}

// ProjectionFromPack returns the serveable PriceFile projection of the pack
// — byte-for-byte the projection ServeCatalogFromPack seats into its
// pricer — without building or seating a pricer. The durable rates
// promotion plans the models_pricing materialization against exactly this
// projection (PlanCatalogFromPack), so the materialized table can never
// diverge from the prices a pack-seated pricer serves. Same load + gates as
// ServeCatalogFromPack: invalid or unservable packs are errors.
func ProjectionFromPack(packJSON []byte) (PriceFile, error) {
	return projectionFromPackAt(packJSON, time.Now().UTC())
}

func projectionFromPackAt(packJSON []byte, now time.Time) (PriceFile, error) {
	_, cat, err := LoadRefPack(packJSON)
	if err != nil {
		return PriceFile{}, fmt.Errorf("reference pack: %w", err)
	}
	pf, _, err := buildCatalogServe(cat, now)
	if err != nil {
		return PriceFile{}, err
	}
	return pf, nil
}
