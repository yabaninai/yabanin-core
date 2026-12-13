package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/stretchr/testify/require"
)

func fuzzSeedBatchStoreAdmission(f *fuzzSeedRegistrar) {
	f.Add(false, "org-1")
	f.Add(true, "")
	f.Add(true, "org-1")
	f.Fuzz(func(t *testing.T, configured bool, org string) {
		t.Helper()
		gw := &gateway{}
		if configured {
			gw.batchStore = new(batchstore.Store)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/batches", nil)
		req.Header.Set("X-Org-Id", org)
		rec := httptest.NewRecorder()

		store, resolvedOrg, ok := gw.batchesStoreOr503(rec, req)
		switch {
		case !configured:
			assertBatchAdmissionDenied(t, rec, store, resolvedOrg, ok, http.StatusServiceUnavailable,
				`{"error":{"type":"service_unavailable_error","message":"batch API requires a database-backed gateway"}}`)
		case org == "":
			assertBatchAdmissionDenied(t, rec, store, resolvedOrg, ok, http.StatusUnauthorized,
				`{"error":{"type":"authentication_error","message":"org resolution failed"}}`)
		default:
			require.True(t, ok)
			require.Same(t, gw.batchStore, store)
			require.Equal(t, org, resolvedOrg)
			require.Empty(t, rec.Body.String())
		}
	})
}

func assertBatchAdmissionDenied(t *testing.T, rec *httptest.ResponseRecorder, store *batchstore.Store, org string, ok bool, status int, body string) {
	t.Helper()
	require.False(t, ok)
	require.Nil(t, store)
	require.Empty(t, org)
	require.Equal(t, status, rec.Code)
	require.JSONEq(t, body, rec.Body.String())
}

func fuzzSeedBatchLineRecorder(f *fuzzSeedRegistrar) {
	f.Add([]byte(`{"ok":true}`), false)
	f.Add([]byte{}, true)
	f.Fuzz(func(t *testing.T, payload []byte, explicitStatus bool) {
		t.Helper()
		rec := newBatchLineRecorder()
		rec.Header().Set("X-Test", "batch-line")
		wantStatus := http.StatusOK
		if explicitStatus {
			wantStatus = http.StatusBadRequest
			rec.WriteHeader(wantStatus)
		}
		n, err := rec.Write(payload)
		require.NoError(t, err)
		require.Equal(t, len(payload), n)
		rec.Flush()
		require.Equal(t, wantStatus, rec.code)
		require.Equal(t, "batch-line", rec.Header().Get("X-Test"))
		require.True(t, bytes.Equal(payload, rec.body.Bytes()), "Flush changed the recorded response body")
	})
}

func fuzzSeedBatchLineRunnerCancellation(f *fuzzSeedRegistrar) {
	f.Add("hello", true)
	f.Add("hello", false)
	f.Fuzz(func(t *testing.T, content string, cancelled bool) {
		t.Helper()
		gw, hits, _ := newAdmissionMatrixGateway(t)
		gw.fair = router.NewFairAdmission(router.FairAdmissionConfig{Capacity: 1})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		batch := &batchstore.Batch{OrgID: "org-batch"}
		if cancelled {
			batch.ID, batch.APIKeyID = "batch_cancelled", "key-batch"
			cancel()
		}
		line := batchstore.Line{RequestID: "req_batch_line", RequestBody: fuzzBatchChatBody(t, content)}
		result := gw.batchLineRunner(ctx, batch, line)
		if cancelled {
			require.Equal(t, http.StatusInternalServerError, result.Status)
			require.EqualError(t, result.Err, "chat pipeline produced no response")
			require.Empty(t, result.Body)
			require.Zero(t, hits.Load(), "a cancelled line must not reach the provider")
			return
		}
		require.NoError(t, result.Err)
		require.Equal(t, http.StatusOK, result.Status, string(result.Body))
		require.Contains(t, string(result.Body), `"id":"cmpl"`)
		require.Equal(t, int64(1), hits.Load())
	})
}

func fuzzBatchChatBody(t *testing.T, content string) []byte {
	t.Helper()
	content = content[:min(len(content), 256)]
	body, err := json.Marshal(map[string]any{
		"model":    "m",
		"messages": []map[string]string{{"role": "user", "content": content}},
	})
	require.NoError(t, err)
	return body
}

func fuzzSeedBatchObjectResponse(f *fuzzSeedRegistrar) {
	f.Add("", false)
	f.Add(`{"owner":"test"}`, true)
	f.Add("null", false)
	f.Add(`{"incomplete":`, true)
	f.Fuzz(func(t *testing.T, metadata string, completed bool) {
		t.Helper()
		batch := batchResponseFixture(metadata, completed)
		rec := httptest.NewRecorder()
		writeBatchObject(rec, &batch)

		if metadata != "" && !json.Valid([]byte(metadata)) {
			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.JSONEq(t, `{"error":{"type":"api_error","message":"batch serialization failed"}}`, rec.Body.String())
			return
		}
		assertBatchObjectResponse(t, rec, metadata, completed)
	})
}

func batchResponseFixture(metadata string, completed bool) batchstore.Batch {
	batch := batchstore.Batch{
		ID: "batch-1", Endpoint: "/v1/chat/completions", Status: "finalizing",
		InputFileID: "input-1", OutputFileID: "output-1", ErrorFileID: "error-1",
		TotalCount: 5, CompletedCount: 2, FailedCount: 1, LastError: "upstream timeout",
		CreatedAt: time.Unix(10, 0), ExpiresAt: time.Unix(40, 0),
		Metadata: json.RawMessage(metadata),
	}
	if completed {
		batch.Status = "completed"
		batch.CompletedAt = time.Unix(30, 0)
	}
	return batch
}

func assertBatchObjectResponse(t *testing.T, rec *httptest.ResponseRecorder, metadata string, completed bool) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fields))
	if completed {
		require.Equal(t, `"completed"`, string(fields["status"]))
		require.Equal(t, "30", string(fields["completed_at"]))
	} else {
		require.Equal(t, `"finalizing"`, string(fields["status"]))
		require.NotContains(t, fields, "completed_at")
	}
	if metadata == "" {
		require.NotContains(t, fields, "metadata")
	} else {
		encoded, err := json.Marshal(json.RawMessage(metadata))
		require.NoError(t, err)
		require.Equal(t, encoded, []byte(fields["metadata"]))
	}
	delete(fields, "status")
	delete(fields, "completed_at")
	delete(fields, "metadata")
	remaining, err := json.Marshal(fields)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"id":"batch-1", "object":"batch", "endpoint":"/v1/chat/completions",
		"input_file_id":"input-1", "output_file_id":"output-1", "error_file_id":"error-1",
		"created_at":10, "expires_at":40, "last_error":"upstream timeout",
		"request_counts":{"total":5,"completed":2,"failed":1}
	}`, string(remaining))
}
