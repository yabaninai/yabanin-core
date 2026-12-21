package cli

// The unit pricing seeds pin how an operator snapshot reaches a gateway: an
// absent setting leaves every unit unpriced, a valid file serves its rates and
// is reported with its digest and as-of date, and an unusable file refuses
// startup.

import (
	"path/filepath"
	"testing"

	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/stretchr/testify/require"
)

// unitPricingSeedSnapshot prices one speech model and one service check per character.
const unitPricingSeedSnapshot = `{"source":"operator seed fixture","date":"2026-12-19","currency":"USD","units":[{"provider":"openai","model":"tts-1","unit":"per_character","rate":0.0025},{"provider":"pack-service","model":"test-check","unit":"per_character","rate":0.0025}]}`

func fuzzSeedUnitPricing(f *fuzzSeedRegistrar) {
	adGapDispatch(f,
		unitPricingSeedAbsentLeavesUnitsUnpriced,
		unitPricingSeedSnapshotServesRates,
		unitPricingSeedNonCalendarDateWarns,
		unitPricingSeedUnusableFileRefusesStartup,
		unitPricingSeedHopRefusedWithoutSnapshot,
		unitPricingSeedHopPricedFromSnapshot,
		unitPricingSeedHopQuoteBound,
		fairAdmissionSeedDefaults,
	)
}

func unitPricingSeedAbsentLeavesUnitsUnpriced(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	t.Setenv("YABANIN_UNIT_PRICING_FILE", "")
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	table, ok := gw.unitPricer.(*pricing.UnitFilePricer)
	require.True(t, ok)
	require.Zero(t, table.Provenance().Entries, "the default table is empty")
	_, ok = gw.unitPrice(text, "tts-1", pricing.UnitPerCharacter)
	require.False(t, ok)
	require.Contains(t, logs.String(), "unit pricing catalog wired | entries=0 |")
	require.NotContains(t, logs.String(), "unit pricing snapshot loaded")
}

func unitPricingSeedSnapshotServesRates(t *testing.T, text string) {
	t.Helper()
	t.Setenv("YABANIN_UNIT_PRICING_FILE", writeUnitPricingSnapshot(t, unitPricingSeedSnapshot))
	w, gw, logs := gwGapWiring(t)
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	table, ok := gw.unitPricer.(*pricing.UnitFilePricer)
	require.True(t, ok)
	entry, ok := gw.unitPrice("openai", "tts-1", pricing.UnitPerCharacter)
	require.True(t, ok)
	require.Equal(t, pricing.UnitEntry{Provider: "openai", Model: "tts-1", Unit: pricing.UnitPerCharacter, Rate: 0.0025}, entry)
	_, ok = gw.unitPrice("openai", "tts-1", pricing.UnitPerImage)
	require.False(t, ok, "a unit kind the row does not price stays unpriced")
	_, ok = gw.unitPrice(text, "tts-1", pricing.UnitPerCharacter)
	require.False(t, ok)
	for _, want := range []string{
		"unit pricing catalog wired | entries=2 |",
		"unit pricing snapshot loaded",
		"sha256=" + snapshotDigest(unitPricingSeedSnapshot),
		"as_of=2026-12-19",
		"source=operator seed fixture",
	} {
		require.Contains(t, logs.String(), want)
	}
	require.Len(t, table.File().Units, 2, "lookups leave the table as loaded")
}

func unitPricingSeedNonCalendarDateWarns(t *testing.T, text string) {
	t.Helper()
	raw := `{"source":"` + text + `","date":"2026-12-19T00:00:00Z","currency":"USD","units":[{"provider":"openai","model":"tts-1","unit":"per_character","rate":0.0025}]}`
	t.Setenv("YABANIN_UNIT_PRICING_FILE", writeUnitPricingSnapshot(t, raw))
	w, gw, logs := gwGapWiring(t)
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	require.Contains(t, logs.String(), "unit pricing snapshot date is not a calendar day; paid service hops stay unpriced | as_of=2026-12-19T00:00:00Z")
	require.Contains(t, logs.String(), "source="+text)
	entry, ok := gw.unitPrice("openai", "tts-1", pricing.UnitPerCharacter)
	require.True(t, ok, "audio and image metering still price from the table")
	require.Equal(t, pricing.UnitEntry{Provider: "openai", Model: "tts-1", Unit: pricing.UnitPerCharacter, Rate: 0.0025}, entry)
}

func unitPricingSeedUnusableFileRefusesStartup(t *testing.T, text string) {
	t.Helper()
	const row = `{"provider":"openai","model":"tts-1","unit":"per_character","rate":0.0025}`
	const head = `{"source":"operator seed fixture","date":"2026-12-19","currency":"USD","units":[`
	for _, tc := range []struct{ name, setting, raw, reason string }{
		{name: "relative path", setting: "units.json", reason: "unit pricing: expected absolute file path"},
		{name: "missing file", setting: filepath.Join(t.TempDir(), text), reason: "no such file or directory"},
		{name: "malformed json", raw: `{` + text, reason: "YABANIN_UNIT_PRICING_FILE: parse unit file:"},
		{name: "unknown member", raw: head + row + `],"` + text + `":"x"}`, reason: "unknown"},
		{name: "duplicate member", raw: `{"source":"` + text + `","source":"again","date":"2026-12-19","currency":"USD","units":[` + row + `]}`, reason: "duplicate"},
		{name: "ambiguous model", raw: head + row + `,` + row + `]}`, reason: "duplicate entry for openai:tts-1"},
		{name: "rate omitted", raw: head + `{"provider":"openai","model":"tts-1","unit":"per_character"}]}`, reason: "rate is required"},
		{name: "unknown unit", raw: head + `{"provider":"openai","model":"tts-1","unit":"` + text + `","rate":0.0025}]}`, reason: "unknown unit kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.raw != "" {
				tc.setting = writeUnitPricingSnapshot(t, tc.raw)
			}
			t.Setenv("YABANIN_UNIT_PRICING_FILE", tc.setting)
			w, gw, _ := gwGapWiring(t)
			err := buildGatewayAccountingWithUnitPrices(t.Context(), w, gw)
			require.ErrorContains(t, err, tc.reason)
			require.Nil(t, gw.unitPricer, "a refused snapshot installs nothing")
		})
	}
}

func unitPricingSeedHopRefusedWithoutSnapshot(t *testing.T, _ string) {
	t.Helper()
	requirePackServiceHopUnpriced(t, newSnapshotPackServiceChat(t))
}

func unitPricingSeedHopPricedFromSnapshot(t *testing.T, _ string) {
	t.Helper()
	requirePackServiceHopPriced(t, newSnapshotPackServiceChat(t), snapshotDigest(packServiceSnapshotRaw))
}

func unitPricingSeedHopQuoteBound(t *testing.T, _ string) {
	t.Helper()
	requirePackServiceHopQuoteBound(t)
}

// Zero overrides keep the library defaults.
func fairAdmissionSeedDefaults(t *testing.T, _ string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.FairAdmissionEnabled = true
	require.NoError(t, buildGatewayAccountingWithUnitPrices(t.Context(), w, gw))
	require.NotNil(t, gw.fair)
	for _, want := range []string{"fair admission enabled", "capacity=256", "max_per_tenant=64", "queue_limit=32"} {
		require.Contains(t, logs.String(), want)
	}
}
