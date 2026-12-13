package cache

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/embeddings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingEntryStore also keeps the last persisted entry, so the test can
// check the vector the worker carried and not only that a write happened.
type countingEntryStore struct {
	mu   sync.Mutex
	last *Entry
	puts atomic.Int32
}

func (s *countingEntryStore) Put(_ context.Context, e *Entry) (string, error) {
	s.mu.Lock()
	s.last = e
	s.mu.Unlock()
	s.puts.Add(1)
	return "id", nil
}

func (s *countingEntryStore) lastEntry() *Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Without an embedding service the gateway wires NoopClient: the exact layer
// is still written and reused, and no pgvector job is queued to fail at
// Store.Put.
func TestCacheService_NoopEmbedderWritesExactLayerOnly(t *testing.T) {
	rdb := redisContainer(t)
	ctx := context.Background()
	prompt := json.RawMessage(`{"messages":[{"role":"user","content":"noop embedder prompt"}]}`)
	response := json.RawMessage(`{"id":"resp","choices":[]}`)
	ri := RouteIdentity{OrgID: "noop-org", Model: "m", Version: "1"}

	noop := NewCacheService(ctx, nil, rdb, &embeddings.NoopClient{}, slog.New(slog.DiscardHandler), false)
	t.Cleanup(func() { noop.writer.StopWithTimeout(5 * time.Second) })
	require.NoError(t, noop.Write(ctx, ri, prompt, response, 1, 1))
	queued, dropped, _ := noop.WriterStats()
	assert.Zero(t, queued, "a job that cannot carry a vector is never queued")
	assert.Zero(t, dropped, "it is not a queue rejection either")
	hit, err := noop.LookupWithResult(ctx, ri, prompt)
	require.NoError(t, err)
	require.NotNil(t, hit, "the exact layer still reuses the response")
	assert.JSONEq(t, string(response), string(hit.Data))
	assert.Equal(t, "exact", hit.SourceType)

	// Control: a real embedder keeps queueing the pgvector copy, and the
	// persisted entry still carries that embedder's vector.
	vector := makeTestEmbedding(384, 0.1)
	real := NewCacheService(ctx, nil, rdb, &embeddings.StaticClient{Embedding: vector}, slog.New(slog.DiscardHandler), false)
	t.Cleanup(func() { real.writer.StopWithTimeout(5 * time.Second) })
	store := &countingEntryStore{}
	real.writer.store = store
	require.NoError(t, real.Write(ctx, RouteIdentity{OrgID: "real-org", Model: "m", Version: "1"}, prompt, response, 1, 1))
	waitFor(t, func() bool { _, _, written := real.writer.Stats(); return written == 1 }, 5*time.Second)
	assert.Equal(t, int32(1), store.puts.Load())
	stored := store.lastEntry()
	require.NotNil(t, stored, "the worker persisted the entry")
	assert.Equal(t, vector, stored.Embedding, "the configured embedding reached the store")

	// The store's vector validation is untouched: a vectorless entry is refused.
	_, err = NewStore(nil).Put(ctx, &Entry{OrgID: "o", ModelTier: "m", PromptHash: "h", Response: response})
	require.ErrorContains(t, err, "embedding must have at least one dimension")
}
