package cli

// The operator unit price snapshot reaches a gateway through its startup
// accounting; unit prices and the pack service planner then read one table.

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

// packServiceSnapshotRaw is the table packServicePriceFixture builds its
// pricer from, so a binding pinned to that pricer's digest matches the file.
const packServiceSnapshotRaw = `{"source":"operator test fixture","date":"2026-12-19","currency":"USD","units":[{"provider":"pack-service","model":"test-check","unit":"per_character","rate":0.0025}]}`

// snapshotDigest is the identity of a snapshot's bytes, computed without the
// loader: the digest a binding pins and the loader reports must both equal it.
func snapshotDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func writeUnitPricingSnapshot(t *testing.T, raw string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "units.json")
	require.NoError(t, os.WriteFile(name, []byte(raw), 0o600))
	return name
}

func newSnapshotPackServiceChat(t *testing.T) *packServiceChat {
	t.Helper()
	c := newPackServiceChat(t, packServiceTestReply(packServiceNoFindings))
	c.assign(t, packServiceTestOrg, "scan.check", "marker", "mandatory", "5s")
	require.Equal(t, snapshotDigest(packServiceSnapshotRaw), c.prices.Provenance().SHA256, "the pinned fixture and the snapshot file must be the same bytes")
	return c
}

// wireUnitPricing runs the production accounting wiring over the chat
// fixture with YABANIN_UNIT_PRICING_FILE set to snapshot, or unset when it is
// empty. Every database query of the fixture fails: there is no database. The
// fixture keeps its own whitelist double, since the installed loader would
// otherwise deny every request as unverifiable.
func (c *packServiceChat) wireUnitPricing(t *testing.T, snapshot string) *captureLog {
	t.Helper()
	deps, _, _ := wireTestDeps(t, t.Context(), c.gw.cfg)
	deps.pool.Close()
	logs := &captureLog{}
	t.Setenv("YABANIN_UNIT_PRICING_FILE", snapshot)
	w, err := newGatewayWiring(c.gw.cfg, nil, deps.pool, slog.New(logs), t.Context(), PolicyWiring{}, JWTWiring{}, CircuitScopeWiring{})
	require.NoError(t, err)
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, c.gw))
	c.gw.wl = &rt02Access{}
	return logs
}

// requirePackServiceHopUnpriced: a pinned binding has no price without a snapshot.
func requirePackServiceHopUnpriced(t *testing.T, c *packServiceChat) {
	t.Helper()
	c.wireUnitPricing(t, "")
	require.NoError(t, c.install(t, c.document(), nil))
	decl := c.gw.packServices.assignments[packServiceTestOrg].decl
	_, plan, err := c.gw.packServices.planner.prepare(t.Context(), decl, verticals.Request{Prompt: "hello"}, budget.Request{OrgID: packServiceTestOrg})
	require.ErrorIs(t, err, errPackServiceUnpriced)
	require.Zero(t, plan)
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusServiceUnavailable, "pack_service_unavailable")
	require.Equal(t, 0, c.model.totalCalls())
	require.Zero(t, c.service.count.Load(), "a hop without a price is never dispatched")
	require.Empty(t, c.meter.planned)
	require.Empty(t, c.events)
}

// requirePackServiceHopPriced: the same binding prices hello, five characters
// at 0.0025 USD, to exactly packServiceChatBound and carries the snapshot's
// digest and as-of date in its receipt.
func requirePackServiceHopPriced(t *testing.T, c *packServiceChat, digest string) {
	t.Helper()
	logs := c.wireUnitPricing(t, writeUnitPricingSnapshot(t, packServiceSnapshotRaw))
	require.Contains(t, logs.String(), "unit pricing snapshot loaded")
	require.Contains(t, logs.String(), "sha256="+digest)
	require.Contains(t, logs.String(), "as_of=2026-12-19")
	require.NoError(t, c.install(t, c.document(), nil))
	require.Same(t, packServicePrices(c.gw.unitPricer), c.gw.packServices.planner.prices, "the planner prices from the loaded snapshot")
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "clean", rec.Header().Get(packServiceCoverageHeader))
	require.Equal(t, 1, c.model.totalCalls())
	require.EqualValues(t, 1, c.service.count.Load())
	require.Len(t, c.meter.planned, 1)
	require.Equal(t, []budget.Request{withUnitDemand(budget.Request{OrgID: packServiceTestOrg,
		Chain: []budget.ChainHop{{Provider: "pack-service", Model: "test-check"}}}, pricing.UnitPerCharacter, 5)}, c.meter.planned,
		"hello is five characters billed on the pinned row")
	c.requireHop(t, packServiceTestOrg, eventpub.PackServiceCheckedNoMatch)
	for _, ev := range c.events {
		if ev.Endpoint == "pack_service" {
			require.Equal(t, digest, ev.PackService.PriceDigest)
			require.Equal(t, "2026-12-19", ev.PackService.PriceAsOf)
			require.Equal(t, 5, ev.PackService.Quantity)
			require.Equal(t, "priced", ev.PackService.CostStatus)
		}
	}
}

// requirePackServiceHopQuoteBound: a controller quoting one micro-USD less than
// the snapshot's bound refuses the hop, so the accepted bound is exact.
func requirePackServiceHopQuoteBound(t *testing.T) {
	t.Helper()
	c := newSnapshotPackServiceChat(t)
	c.meter = &packServiceAdmissionFixture{bound: packServiceChatBound - 1}
	c.wireUnitPricing(t, writeUnitPricingSnapshot(t, packServiceSnapshotRaw))
	require.NoError(t, c.install(t, c.document(), nil))
	rec := packServiceChatPost(t, c.gw, packServiceTestOrg, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusServiceUnavailable, "pack_service_unavailable")
	require.Equal(t, 0, c.model.totalCalls())
	require.Zero(t, c.service.count.Load())
	require.Len(t, c.meter.planned, 1, "the hop is priced from the snapshot before the quote is refused")
	require.Empty(t, c.meter.reserved)
	require.Empty(t, c.events)
}

func TestUnitPricingSnapshotPricesPackServiceHop(t *testing.T) {
	t.Run("refused without a snapshot", func(t *testing.T) {
		requirePackServiceHopUnpriced(t, newSnapshotPackServiceChat(t))
	})
	t.Run("priced exactly from the snapshot", func(t *testing.T) {
		requirePackServiceHopPriced(t, newSnapshotPackServiceChat(t), snapshotDigest(packServiceSnapshotRaw))
	})
	t.Run("controller quote must equal the snapshot bound", requirePackServiceHopQuoteBound)
}

// TestPackServicePricingStaysWithItsGateway: the snapshot stands in as the
// process default for one accounting build. The default is the same table
// again after a priced build and after a refused file, a gateway built
// without the setting prices nothing from another gateway's snapshot, and a
// gateway without a database never reads the file.
func TestPackServicePricingStaysWithItsGateway(t *testing.T) {
	before := pricing.DefaultUnitPricer()

	t.Setenv("YABANIN_UNIT_PRICING_FILE", writeUnitPricingSnapshot(t, packServiceSnapshotRaw))
	w, gw, _ := gwGapWiring(t)
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	entry, ok := gw.unitPrice("pack-service", "test-check", pricing.UnitPerCharacter)
	require.True(t, ok, "the gateway priced from the snapshot")
	require.Equal(t, pricing.UnitEntry{Provider: "pack-service", Model: "test-check", Unit: pricing.UnitPerCharacter, Rate: 0.0025}, entry)
	require.Same(t, before, pricing.DefaultUnitPricer(), "a priced build restores the default it found")

	t.Setenv("YABANIN_UNIT_PRICING_FILE", writeUnitPricingSnapshot(t, `{`))
	w, gw, _ = gwGapWiring(t)
	require.Error(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	require.Same(t, before, pricing.DefaultUnitPricer(), "a refused file leaves the default in place")
	require.Nil(t, gw.unitPricer)

	t.Setenv("YABANIN_UNIT_PRICING_FILE", "")
	w, gw, _ = gwGapWiring(t)
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	_, ok = gw.unitPrice("pack-service", "test-check", pricing.UnitPerCharacter)
	require.False(t, ok, "a gateway without the setting shares no other gateway's table")

	t.Setenv("YABANIN_UNIT_PRICING_FILE", "units.json")
	w, gw, _ = gwGapWiring(t)
	w.pool = nil
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw), "without a database the unusable file is not read")
	require.Nil(t, gw.unitPricer)
}
