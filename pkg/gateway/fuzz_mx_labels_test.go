package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/stretchr/testify/require"
)

func fuzzMxGapLabels(f *fuzzSeedRegistrar) {
	mxGapDispatch(f, mxGapLabelsRejectMissing, mxGapLabelsWarnMissing, mxGapLabelsDropSecret,
		mxGapLabelsBridgeToHeaders, mxGapLabelsBridgeFromFallback)
}

func mxGapRequiredLabelGateway(t *testing.T, onMissing string) *gateway {
	t.Helper()
	compiled, err := (labels.Policy{AllowedKeys: []string{"*"}, OnMissing: onMissing, RequiredKeys: []string{"issue"}}).Compile()
	require.NoError(t, err)
	return &gateway{labelPolicy: func(context.Context, string) *labels.Compiled { return compiled }}
}

func mxGapLabelRequest(t *testing.T) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
}

func mxGapLabelMetrics(t *testing.T) {
	t.Helper()
	dropped, requests := metrics.LabelsDroppedTotal, metrics.LabelsRequestsTotal
	t.Cleanup(func() { metrics.LabelsDroppedTotal, metrics.LabelsRequestsTotal = dropped, requests })
	metrics.LabelsDroppedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "mx_test_labels_dropped_total"}, []string{"reason"})
	metrics.LabelsRequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "mx_test_label_requests_total"}, []string{"has_labels"})
}

func mxGapLabelsRejectMissing(t *testing.T, _ string) {
	t.Helper()
	rec := httptest.NewRecorder()
	mxGapRequiredLabelGateway(t, "reject").labelsMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("label rejection reached downstream")
	})).ServeHTTP(rec, mxGapLabelRequest(t))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.JSONEq(t, `{"error":{"message":"","type":"missing_required_labels"}}`, rec.Body.String())
}

func mxGapLabelsWarnMissing(t *testing.T, _ string) {
	t.Helper()
	mxGapLabelMetrics(t)
	rec := httptest.NewRecorder()
	var seen labels.Set
	mxGapRequiredLabelGateway(t, "warn").labelsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = labelsFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, mxGapLabelRequest(t))
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Empty(t, seen)
	require.Equal(t, "issue", rec.Header().Get("X-Yabanin-Labels-Missing"))
}

func mxGapLabelsDropSecret(t *testing.T, _ string) {
	t.Helper()
	mxGapLabelMetrics(t)
	gw := &gateway{taskTag: "from-env"}
	req := mxGapLabelRequest(t)
	req.Header.Set("X-Yabanin-Task", "from-header")
	req.Header.Set(labels.HeaderName, "task=from-label,leak=sk-"+strings.Repeat("A", 40))
	rec := httptest.NewRecorder()
	var seen labels.Set
	var labelHeader string
	gw.labelsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, labelHeader = labelsFrom(r.Context()), r.Header.Get(labels.HeaderName)
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, labels.Set{"task": "from-header"}, seen)
	require.Empty(t, labelHeader)
	require.Equal(t, "leak:secret_like", rec.Header().Get("X-Yabanin-Labels-Dropped"))
	require.InDelta(t, 1, testutil.ToFloat64(metrics.LabelsDroppedTotal.WithLabelValues("secret_like")), 1e-9)
}

func mxGapLabelsBridgeToHeaders(t *testing.T, _ string) {
	t.Helper()
	mxGapLabelMetrics(t)
	gw := &gateway{}
	req := mxGapLabelRequest(t)
	req.Header.Set(labels.HeaderName, "issue=PAY-1,task=PAY-1,git.repo=org/repo")
	rec := httptest.NewRecorder()
	var issue, task, repo, labelHeader string
	gw.labelsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issue = labelsFrom(r.Context())["issue"]
		task, repo, labelHeader = r.Header.Get("X-Yabanin-Task"), r.Header.Get("X-Yabanin-Repo"), r.Header.Get(labels.HeaderName)
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, "PAY-1", issue)
	require.Equal(t, "PAY-1", task)
	require.Equal(t, "org/repo", repo)
	require.Empty(t, labelHeader)
}

func mxGapLabelsBridgeFromFallback(t *testing.T, _ string) {
	t.Helper()
	req := mxGapLabelRequest(t)
	req.Header.Set("X-Yabanin-Repo", "org/repo")
	var result labels.Result
	bridgeLabels(&gateway{taskTag: "ci-task"}, req, &result)
	require.Equal(t, labels.Set{"task": "ci-task", "git.repo": "org/repo"}, result.Labels)
	require.Empty(t, req.Header.Get("X-Yabanin-Task"))
	require.Equal(t, "org/repo", req.Header.Get("X-Yabanin-Repo"))
}
