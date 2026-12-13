package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

func fuzzSbGapEndpoints(f *fuzzSeedRegistrar) {
	sbGapDispatch(f, sbGapRerankOversize, sbGapEmbeddingsOversize)
}

// sbGapLongBody supplies bounded fixtures without allocating their full size.
type sbGapLongBody struct{}

// Read fills the requested portion of the fixture with zeros.
func (sbGapLongBody) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func sbGapRerankOversize(t *testing.T, text string) {
	t.Helper()
	sbGapOversize(t, "/v1/rerank", `{"model":"m","query":"`+text+`","documents":["doc"]}`, rerankResponseLimit)
}

func sbGapEmbeddingsOversize(t *testing.T, text string) {
	t.Helper()
	sbGapOversize(t, "/v1/embeddings", `{"model":"m","input":"`+text+`"}`, embeddingsResponseLimit)
}

func sbGapOversize(t *testing.T, path, body string, limit int64) {
	t.Helper()
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != path {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.FormatInt(limit+1, 10))
		if _, err := io.CopyBuffer(w, io.LimitReader(sbGapLongBody{}, limit+1), make([]byte, 256<<10)); err != nil {
			t.Errorf("write oversized fixture: %v", err)
		}
	}))
	t.Cleanup(up.Close)
	gw := r105TestGateway(t, resolver.ModelInfo{ModelName: "canonical", Provider: "openai", UpstreamURL: up.URL, Enabled: true})
	store := &fakeInvocationStore{}
	gw.invocations = store
	var rec *httptest.ResponseRecorder
	if path == "/v1/embeddings" {
		rec = postEmbeddings(t, gw, body)
	} else {
		rec = postR105(t, gw, path, body, nil)
	}
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Equal(t, "api_error", errorType(t, rec))
	require.Equal(t, "upstream response too large", paidUnaryEnvelope(t, rec).Message)
	require.Equal(t, "false", rec.Header().Get("X-Should-Retry"))
	require.Equal(t, int64(1), hits.Load())
	require.Len(t, store.admitted, 1)
	require.Empty(t, store.facts)
}
