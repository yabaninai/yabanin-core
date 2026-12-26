package consumer

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/credits"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Review-2 and rollout controls for the tool-fact identity split (the
// tool_calls/tool_call_invocations invocation_id columns). The writer under
// test selects statement bytes from the event's own identity — these tests
// pin the domain branches and the edges a coarse or over-caching design gets wrong:
//
//   - legacy identity: the exact legacy bytes verbatim, and the NULL-domain
//     probe — a minted sibling sharing the client request-id never
//     satisfies the legacy existence check;
//   - minted identity: invocation bytes, per-entry replay, no existence
//     probe at all — a partially written prior attempt cannot suppress the
//     missing names or occurrences;
//   - two invocations sharing one client request-id keep independent facts;
//   - existence is established only by a clean row or pgx.ErrNoRows: an
//     unexpected probe error fails the enrichment.

// toolFactSampleTwoTools is a retained upstream sample with two distinct
// tool names, one occurrence each.
const toolFactSampleTwoTools = `{"choices":[{"message":{"tool_calls":[
	{"id":"call-a","type":"function","function":{"name":"list_projects","arguments":"{\"q\":\"a\"}"}},
	{"id":"call-b","type":"function","function":{"name":"list_labels","arguments":"{}"}}]}}]}`

// factCaptureTx is the smallest delivery-transaction double for direct
// writer calls: both surfaces delegate to the capturing mock.
type factCaptureTx struct{ db *retCaptureDB }

func (t *factCaptureTx) Exec(ctx context.Context, q string, args ...any) (pgconn.CommandTag, error) {
	return t.db.Exec(ctx, q, args...)
}

func (t *factCaptureTx) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	return t.db.QueryRow(ctx, q, args...)
}

func (t *factCaptureTx) Commit(context.Context) error   { return nil }
func (t *factCaptureTx) Rollback(context.Context) error { return nil }

// matchingFacts returns the canonical terminal facts bound to this
// delivery's identity (the wire-vs-facts equivalence check compares them).
func matchingFacts(rid, inv string) map[string]any {
	facts := chargedTerminalFacts()
	facts["request_id"] = rid
	if inv != "" {
		facts["invocation_id"] = inv
	} else {
		delete(facts, "invocation_id")
	}
	return facts
}

// toolFactEvent builds a request.completed message carrying the two-tool
// retained sample under the given identity.
func toolFactEvent(id, rid, inv string) redis.XMessage {
	msg := invocationChargedMsg(id)
	msg.Values["request_id"] = rid
	if inv != "" {
		msg.Values["invocation_id"] = inv
	} else {
		delete(msg.Values, "invocation_id")
	}
	msg.Values["upstream_response"] = toolFactSampleTwoTools
	return msg
}

// toolFactInserts returns every recorded tool-fact insert for one table.
func toolFactInserts(t *testing.T, db *retCaptureDB, table string) []retCall {
	t.Helper()
	var out []retCall
	for _, call := range db.calls {
		if strings.Contains(call.query, "INSERT INTO "+table+" ") {
			out = append(out, call)
		}
	}
	return out
}

// duplicateExecTags makes every request_logs insert conflict, routing the
// delivery through the duplicate-invocation enrichment path.
func duplicateExecTags(db *retCaptureDB, mu *sync.Mutex) {
	db.ExecFn = func(_ context.Context, q string, args ...any) (pgconn.CommandTag, error) {
		mu.Lock()
		defer mu.Unlock()
		db.calls = append(db.calls, retCall{query: q, args: args})
		switch {
		case strings.Contains(q, "INSERT INTO request_logs"):
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		case strings.Contains(q, "UPDATE request_admissions"):
			return pgconn.NewCommandTag("UPDATE 1"), nil
		}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
}

// A legacy-domain delivery (no invocation identity) keeps the exact legacy
// statement bytes and never binds an identity: the NULL-domain rows are
// written exactly as the legacy writer wrote them, with no guessed linkage.
func TestToolFactsLegacyDomainKeepsExactLegacyBytes(t *testing.T) {
	const rid = "rid-legacy-domain"
	db := newRetCaptureDB()
	db.QueryRowFn = admissionRow(&fakeRow{vals: []any{"org-abc", "admitted"}}, matchingFacts(rid, ""))
	c := retConsumer(db, &retStubStore{found: true, effective: true})
	require.NoError(t, c.handleRequestCompleteProfile(context.Background(), toolFactEvent("121-1", rid, ""),
		deliveryPolicy{profile: config.LogContentProfileLegacy, retainOriginal: true}))

	names := toolFactInserts(t, db, "tool_calls")
	require.Len(t, names, 2, "both distinct names recorded")
	for _, call := range names {
		assert.Equal(t, toolCallInsertLegacyQuery, call.query, "legacy domain keeps the legacy bytes verbatim")
		assert.Len(t, call.args, 5, "no invocation bind for a nil identity")
	}
	occ := toolFactInserts(t, db, "tool_call_invocations")
	require.Len(t, occ, 2, "both occurrences recorded")
	for _, call := range occ {
		assert.Equal(t, toolCallInvocationInsertLegacyQuery, call.query)
		assert.Len(t, call.args, 6)
	}
}

// Two paid invocations sharing one client request-id: the first delivers
// live, the second arrives as a duplicate (its request_logs insert conflicts)
// and enriches through the identity path. Both keep independent tool facts —
// the sibling's existing rows never suppress the second invocation's.
func TestToolFactsMixedSiblingsShareRequestIDThroughEnrich(t *testing.T) {
	const rid = "rid-shared"
	var mu sync.Mutex
	db := newRetCaptureDB()
	duplicateExecTags(db, &mu)
	c := retConsumer(db, &retStubStore{found: true, effective: true})
	for i := 0; i < 2; i++ {
		inv := fmt.Sprintf("ac4243ad-e481-4194-bf32-0000000002%02d", i)
		wire := admissionRow(&fakeRow{vals: []any{"org-abc", "admitted"}}, matchingFacts(rid, inv))
		db.QueryRowFn = wire
		require.NoError(t, c.handleRequestCompleteProfile(context.Background(), toolFactEvent(fmt.Sprintf("122-%d", i+1), rid, inv),
			deliveryPolicy{profile: config.LogContentProfileLegacy, retainOriginal: true}))
	}
	bound := map[string]bool{}
	mu.Lock()
	defer mu.Unlock()
	for _, call := range append(toolFactInserts(t, db, "tool_calls"), toolFactInserts(t, db, "tool_call_invocations")...) {
		assert.Contains(t, call.query, "ON CONFLICT", "0030 schema picks the invocation bytes")
		for _, arg := range call.args {
			if s, ok := arg.(string); ok && strings.HasPrefix(s, "ac4243ad-") {
				bound[s] = true
			}
		}
	}
	assert.Len(t, bound, 2, "both sibling invocations keep independent tool facts")
}

// A duplicate invocation-bearing delivery never issues the existence
// probe: every entry replays under its own arbiter, so partially written
// prior attempts cannot suppress the missing names or occurrences.
func TestEnrichMintedSkipsProbeAndReplaysPerEntry(t *testing.T) {
	const rid, inv = "rid-partial", "ac4243ad-e481-4194-bf32-000000000301"
	var mu sync.Mutex
	db := newRetCaptureDB()
	duplicateExecTags(db, &mu)
	db.QueryRowFn = func(ctx context.Context, q string, args ...any) pgx.Row {
		mu.Lock()
		if strings.Contains(q, "FROM tool_calls") {
			mu.Unlock()
			t.Errorf("enrichment of an invocation-bearing delivery must not probe tool_calls existentially: %s", q)
		} else {
			mu.Unlock()
		}
		return admissionRow(&fakeRow{vals: []any{"org-abc", "admitted"}}, matchingFacts(rid, inv))(ctx, q, args...)
	}
	c := retConsumer(db, &retStubStore{found: true, effective: true})
	require.NoError(t, c.handleRequestCompleteProfile(context.Background(), toolFactEvent("123-1", rid, inv),
		deliveryPolicy{profile: config.LogContentProfileLegacy, retainOriginal: true}))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, toolFactInserts(t, db, "tool_calls"), 2, "every distinct name replayed")
	require.Len(t, toolFactInserts(t, db, "tool_call_invocations"), 2, "every occurrence replayed")
}

// The legacy existence probe is scoped to the NULL domain:
// a minted sibling row sharing the client request-id must not satisfy it
// and suppress genuine legacy facts. The defense-in-depth branch is proven
// by direct call (the duplicate-invocation gate above it is
// identity-scoped); the unscoped-probe failure mode is the built-in negative
// control — the sibling row WOULD satisfy an unscoped probe and yield zero
// inserts.
func TestEnrichLegacyProbeScopedToNullDomain(t *testing.T) {
	db := newRetCaptureDB()
	var sawNullDomainProbe bool
	db.QueryRowFn = func(_ context.Context, q string, _ ...any) pgx.Row {
		if strings.Contains(q, "FROM tool_calls") {
			if strings.Contains(q, "invocation_id IS NULL") {
				sawNullDomainProbe = true
				return errRow{err: pgx.ErrNoRows} // no legacy rows: only the minted sibling exists
			}
			return &fakeRow{vals: []any{1}} // the coarse probe WOULD find the sibling
		}
		return errRow{err: pgx.ErrNoRows}
	}
	c := retConsumer(db, nil)
	tx := &factCaptureTx{db: db}
	ev := requestEvent{
		requestID: "rid-mixed", orgID: "org-abc",
		requestIDValue: "rid-mixed", orgIDValue: "org-uuid",
		modelUsed: "m", upstreamResponse: toolFactSampleTwoTools,
		invocationIDValue: nil, // legacy domain
	}
	require.NoError(t, c.enrichToolCallsIfAbsent(context.Background(), tx, ev))
	assert.True(t, sawNullDomainProbe, "the legacy probe ran scoped to the NULL domain")
	names := toolFactInserts(t, db, "tool_calls")
	require.Len(t, names, 2, "legacy facts are not suppressed by the minted sibling")
	for _, call := range names {
		assert.Equal(t, toolCallInsertLegacyQuery, call.query)
	}
}

// An unexpected existence-probe error is an enrichment failure, not
// "missing": only pgx.ErrNoRows establishes absence.
func TestEnrichProbeErrorIsNotAbsence(t *testing.T) {
	db := newRetCaptureDB()
	db.QueryRowFn = func(_ context.Context, q string, _ ...any) pgx.Row {
		if strings.Contains(q, "FROM tool_calls") {
			return errRow{err: context.Canceled} // transport failure, not absence
		}
		return errRow{err: pgx.ErrNoRows}
	}
	c := retConsumer(db, nil)
	tx := &factCaptureTx{db: db}
	ev := requestEvent{
		requestID: "rid-probe-err", orgID: "org-abc",
		requestIDValue: "rid-probe-err", orgIDValue: "org-uuid",
		modelUsed: "m", upstreamResponse: toolFactSampleTwoTools,
		invocationIDValue: nil,
	}
	err := c.enrichToolCallsIfAbsent(context.Background(), tx, ev)
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, toolFactInserts(t, db, "tool_calls"), "an errored probe must not fall through to inserts")
}

// A first delivery whose tool-fact INSERT fails must fail the whole delivery
// (rollback, no ack, redelivery): the error is never swallowed into a commit
// and never misread as the unadmitted-terminal park, and no charge intent is
// written behind the failed facts — the aggregate insert precedes them all.
func TestToolFactInsertErrorFailsFirstDelivery(t *testing.T) {
	const rid, inv = "rid-fact-fail", "ac4243ad-e481-4194-bf32-000000000602"
	var mu sync.Mutex
	var occurrenceInserts, settlementJobs int
	db := &mockDB{
		QueryRowFn: admissionRow(&fakeRow{vals: []any{"org-abc", "admitted"}}, matchingFacts(rid, inv)),
		ExecFn: func(_ context.Context, q string, _ ...any) (pgconn.CommandTag, error) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.Contains(q, "INSERT INTO tool_call_invocations"):
				occurrenceInserts++
			case strings.Contains(q, "INSERT INTO settlement_jobs"):
				settlementJobs++
			}
			if strings.Contains(q, "INSERT INTO tool_calls") {
				return pgconn.CommandTag{}, context.Canceled
			}
			return pgconn.NewCommandTag("INSERT 0 1"), nil
		},
	}
	c := NewWithCreditStore(&mockRedis{}, db, "events:queue", silentLogger(), credits.NewStore(nil, silentLogger()))
	err := c.processMessage(context.Background(), toolFactEvent("123-fact-fail", rid, inv))

	require.ErrorIs(t, err, context.Canceled, "a tool-fact insert error fails the delivery")
	require.NotErrorIs(t, err, errUnadmittedTerminal, "an insert error is not the unadmitted park")
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, occurrenceInserts, "the failed aggregate insert precedes the occurrence rows")
	assert.Zero(t, settlementJobs, "no charge intent is written behind the failed facts")
}
