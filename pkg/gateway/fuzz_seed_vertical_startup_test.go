package cli

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

func fuzzSeedVerticalStartup(f *fuzzSeedRegistrar) {
	seedChatReplay(f, []seedChatPosture{seedPackBootRefusals, seedVerticalBindingRefusals, seedVerticalAnnotated,
		func(t *testing.T, _ string) {
			t.Helper()
			checkUndeclaredProgram(t)
		},
		func(t *testing.T, _ string) {
			t.Helper()
			checkVerticalCollision(t)
		},
	})
}

func seedPackBootRefusals(t *testing.T, text string) {
	t.Helper()
	dir := verticalTestEnv(t)
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	t.Setenv(residencyTestDirEnv, dir)
	t.Setenv(residencyTestPinsEnv, verticalPin(residencyTestSG, []byte(text)))
	boot := func(want string) {
		gw, err := buildGateway(config.Gateway{}, nil, nil, testLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
		require.Nil(t, gw)
		require.ErrorContains(t, err, want)
	}
	boot("residency packs require a database")
	r, err := loadResidencyPacks(config.Gateway{}, true)
	require.Nil(t, r)
	require.ErrorContains(t, err, residencyTestSG)
	t.Setenv(residencyTestDirEnv, "")
	t.Setenv(residencyTestPinsEnv, "")
	gw, err := buildGateway(config.Gateway{EncryptionKey: "invalid:" + text}, nil, nil, testLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.Nil(t, gw)
	require.ErrorContains(t, err, "invalid encryption_key")
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", dir)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, []byte(text)))
	boot("vertical packs require a database")
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", text)
	boot("YABANIN_VERTICAL_PACK_PINS")
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin("unknown", []byte(text)))
	requireVerticalFailure(t, true, "unsupported")
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, []byte(text)))
	requireVerticalFailure(t, true, educationID)
}

func seedVerticalBindingRefusals(t *testing.T, text string) {
	t.Helper()
	verticalTestEnv(t)
	requireAssignmentFailure(t, text, true)
	requireAssignmentFailure(t, verticalShippedAssignment, false)
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	packs, err := loadVerticalPacks(config.Gateway{}, true)
	require.NoError(t, err)
	binding := []config.VerticalAssignment{{PackID: educationID, Digest: educationDigest, OrgID: verticalOrgA}}
	empty := verticals.NewRegistry()
	require.ErrorContains(t, enableVerticalProfiles(empty, packs, binding), "cannot enable")
	require.Empty(t, empty.EnabledFor(verticalOrgA))
}

func seedVerticalAnnotated(t *testing.T, text string) {
	t.Helper()
	dir := verticalTestEnv(t)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", dir)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", educationID+"="+educationDigest)
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", assignment(verticalOrgA, educationID, educationDigest))
	reg, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	require.NoError(t, err)
	lib := reg.Get("healthcare_phi")
	require.ErrorIs(t, reg.EnableFor(verticalOrgA, lib.ID()), verticals.ErrTrafficIneligible)
	_, out, err := lib.Transform(t.Context(), verticals.Request{Prompt: text})
	require.ErrorIs(t, err, verticals.ErrTrafficIneligible)
	require.True(t, out.Deny)
	rec := httptest.NewRecorder()
	cc := seedChatContext(t, rec)
	cc.orgID = strings.ToUpper(verticalOrgA)
	cc.req.Messages[0].Content = "student " + text
	metric := metrics.VerticalChatOutcomesTotal.WithLabelValues("annotated")
	before := testutil.ToFloat64(metric)
	require.True(t, (&gateway{verticalReg: reg}).transformChatProjection(t.Context(), rec, cc))
	require.InDelta(t, before+1, testutil.ToFloat64(metric), 0)
	require.Equal(t, "student "+text, cc.req.Messages[0].Content)
}
