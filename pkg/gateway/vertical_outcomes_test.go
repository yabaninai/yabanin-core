package cli

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/openai"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/education"
)

func TestVerticalChatAnnotations_Integration(t *testing.T) {
	verticalTestEnv(t)
	d := startVerticalDelivery(t, assignment(verticalOrgA, educationID, educationDigest))
	annotated := metrics.VerticalChatOutcomesTotal.WithLabelValues("annotated")
	before := testutil.ToFloat64(annotated)
	sample := verticalPrompt("session", "GPA and student records", false)
	d.post(t, "account-b", verticalOrgA, sample, http.StatusOK)
	d.post(t, "account-a", verticalOrgB, verticalPrompt("GPA", "ordinary note", false), http.StatusOK)
	require.InDelta(t, before, testutil.ToFloat64(annotated), 1e-9)
	d.post(t, "account-a", verticalOrgB, sample, http.StatusOK)
	require.InDelta(t, before+1, testutil.ToFloat64(annotated), 1e-9)
}

func TestVerticalChatRefusalOmitsTerms(t *testing.T) {
	verticalTestEnv(t)
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", verticalShippedAssignment)
	reg, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	require.NoError(t, err)
	var logs bytes.Buffer
	rec := httptest.NewRecorder()
	const text = "confidential legal advice"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
	cc := &chatContext{
		l: slog.New(slog.NewJSONHandler(&logs, nil)), r: req, orgID: strings.ToUpper(verticalOrgA),
		req: openai.ChatCompletionRequest{Messages: []openai.ChatMessage{{Role: "user", Content: text}}},
	}
	denied := metrics.VerticalChatOutcomesTotal.WithLabelValues("denied")
	before := testutil.ToFloat64(denied)
	gw := gateway{verticalReg: reg}
	require.False(t, gw.transformChatProjection(t.Context(), rec, cc))
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.InDelta(t, before+1, testutil.ToFloat64(denied), 1e-9)
	require.Contains(t, logs.String(), "vertical transform denied request")
	for _, output := range []string{logs.String(), rec.Body.String()} {
		require.NotContains(t, output, text)
		require.NotContains(t, output, legalID)
	}
}

func TestVerticalCollisionCannotInheritAssignment(t *testing.T) {
	checkVerticalCollision(t)
}

func checkVerticalCollision(t *testing.T) {
	t.Helper()
	verticalTestEnv(t)
	prev := newVerticalRegistry
	preexisting := verticals.NewRegistry()
	require.NoError(t, preexisting.Register(education.New()))
	newVerticalRegistry = func() *verticals.Registry { return preexisting }
	t.Cleanup(func() { newVerticalRegistry = prev })
	requireAssignmentFailure(t, verticalShippedAssignment+","+assignment(verticalOrgA, educationID, educationDigest), true, verticalOrgA, educationDigest)
	require.Empty(t, preexisting.EnabledFor(verticalOrgA))
}
