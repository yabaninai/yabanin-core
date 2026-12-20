package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/credits"
	"github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/stretchr/testify/require"
)

// packServiceReceipt is the gateway's durable receipt for one checked hop.
const packServiceReceipt = `{"outcome":"checked/match","service_id":"sample-service","target":"sample-node","revision":"v1","unit":"per_character","quantity":4,"price_digest":"sha256:190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7","price_as_of":"2026-12-19","cost_status":"priced"}`

// packServiceProducerEvent is chargedProducerEvent as one checked pack service hop;
// packServiceControlEvent is the same charge without the hop.
func packServiceProducerEvent(t *testing.T) eventpublisher.Event {
	t.Helper()
	ev := chargedProducerEvent()
	ev.Endpoint, ev.CostStatus = "pack_service", "priced"
	receipt, err := eventpublisher.ParsePackServiceReceipt(packServiceReceipt)
	require.NoError(t, err)
	ev.PackService = &receipt
	return ev
}

func packServiceControlEvent() eventpublisher.Event {
	ev := chargedProducerEvent()
	ev.CostStatus = "priced"
	return ev
}

func terminalFactsOf(t *testing.T, ev eventpublisher.Event) map[string]any {
	t.Helper()
	facts, err := ev.TerminalAccountingFields()
	require.NoError(t, err)
	typed := make(map[string]any, len(facts))
	for key, value := range facts {
		typed[key] = value
	}
	return typed
}

func wireOf(facts map[string]any) map[string]interface{} {
	wire := make(map[string]interface{}, len(facts))
	for key, value := range facts {
		if s := value.(string); s != "" {
			wire[key] = s
		}
	}
	return wire
}

type packServiceWrites struct {
	mu          sync.Mutex
	intentArgs  [][]any
	logArgs     [][]any
	transitions int
}

func (w *packServiceWrites) exec(_ context.Context, q string, args ...any) (pgconn.CommandTag, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case strings.Contains(q, "INSERT INTO settlement_jobs"):
		w.intentArgs = append(w.intentArgs, args)
	case strings.Contains(q, "INSERT INTO request_logs"):
		w.logArgs = append(w.logArgs, args)
	case strings.Contains(q, "UPDATE request_admissions"):
		w.transitions++
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (w *packServiceWrites) snapshot() (intents, logs [][]any, transitions int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([][]any(nil), w.intentArgs...), append([][]any(nil), w.logArgs...), w.transitions
}

func newPackServiceDelivery(t *testing.T, ev eventpublisher.Event) (*StreamConsumer, *packServiceWrites) {
	t.Helper()
	writes := &packServiceWrites{}
	db := &mockDB{QueryRowFn: admissionRow(1, &fakeRow{vals: []any{ev.OrgID, "admitted"}}, terminalFactsOf(t, ev)), ExecFn: writes.exec}
	return NewWithCreditStore(&mockRedis{}, db, "events", silentLogger(), credits.NewStore(nil, silentLogger())), writes
}

func recoveryFactOf(t *testing.T, ev eventpublisher.Event, facts map[string]any) recoveryFact {
	t.Helper()
	raw, err := json.Marshal(facts)
	require.NoError(t, err)
	return recoveryFact{id: ev.InvocationID, orgID: ev.OrgID, admittedKind: "chat", terminalKind: "chat",
		correlation: ev.RequestID, terminalCorrelation: ev.RequestID, data: raw}
}

// differingIndexes lists the positions where two argument lists disagree.
func differingIndexes(a, b []any) []int {
	var diff []int
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			diff = append(diff, i)
		}
	}
	return diff
}

// The receipt is attribution only: it changes no money, analytics or stored value.
func TestParseRequestEvent_PackServiceReceiptIsFactsOnly(t *testing.T) {
	with := parseRequestEvent(wireOf(terminalFactsOf(t, packServiceProducerEvent(t))))
	without := parseRequestEvent(wireOf(terminalFactsOf(t, packServiceControlEvent())))

	receipt, err := eventpublisher.ParsePackServiceReceipt(packServiceReceipt)
	require.NoError(t, err)
	require.Equal(t, &receipt, with.packService)
	require.Nil(t, without.packService)

	withRow, withoutRow := fullRequestLogRow(with, "sess", nil, 200), fullRequestLogRow(without, "sess", nil, 200)
	require.Equal(t, withoutRow.insertSQL(), withRow.insertSQL(), "the receipt adds no request_logs column")
	for i, col := range withoutRow.cols {
		if col.name != "endpoint" {
			require.Equal(t, withoutRow.args()[i], withRow.args()[i], col.name)
		}
		require.NotContains(t, fmt.Sprint(withRow.args()[i]), "checked/match")
	}
	// The control names no endpoint; that one stored value is the whole difference.
	with.packService, with.raw, with.acct.endpoint = nil, without.raw, without.acct.endpoint
	require.Equal(t, without, with, "quotes, usage, reservations and termination ignore the receipt")
}

func TestParseTerminalFactsEvent_ExposesReceiptAsFacts(t *testing.T) {
	ev := parseTerminalFactsEvent(wireOf(terminalFactsOf(t, packServiceProducerEvent(t))))
	receipt, err := eventpublisher.ParsePackServiceReceipt(packServiceReceipt)
	require.NoError(t, err)
	require.Equal(t, &receipt, ev.packService)
	require.Equal(t, "priced", ev.acct.costStatus)
	require.Equal(t, int64(12), ev.tokensIn)
}

func TestParseRequestEvent_MalformedPackServiceReceiptBindsNothing(t *testing.T) {
	before := packServiceDecodeErrors.Load()
	for name, text := range map[string]string{
		"raw text":        "confidential prompt text",
		"incomplete":      `{"outcome":"checked/match"}`,
		"unknown member":  strings.Replace(packServiceReceipt, `}`, `,"payload":"confidential"}`, 1),
		"unknown outcome": strings.Replace(packServiceReceipt, `"checked/match"`, `"cleared"`, 1),
	} {
		wire := wireOf(terminalFactsOf(t, packServiceProducerEvent(t)))
		wire["pack_service"] = text
		ev := parseRequestEvent(wire)
		require.Nil(t, ev.packService, name)
		require.Equal(t, money.MicroUSD(12300), ev.costQuote, name)
	}
	require.Equal(t, uint64(4), packServiceDecodeErrors.Load()-before)
}

// One delivery, one intent: the receipt neither adds a debit nor changes its amount.
func TestPackServiceReceiptDeliversOnceFromQuotes(t *testing.T) {
	hop := packServiceProducerEvent(t)
	c, writes := newPackServiceDelivery(t, hop)
	require.NoError(t, c.processMessage(t.Context(), redis.XMessage{ID: "50-1", Values: wireOf(terminalFactsOf(t, hop))}))
	intents, logs, transitions := writes.snapshot()
	require.Len(t, intents, 1, "exactly one settlement intent")
	require.Len(t, logs, 1)
	require.Equal(t, 1, transitions)
	for _, arg := range append(intents[0], logs[0]...) {
		require.NotContains(t, fmt.Sprint(arg), "checked/match", "the receipt is never stored or settled")
	}

	control := packServiceControlEvent()
	cControl, controlWrites := newPackServiceDelivery(t, control)
	require.NoError(t, cControl.processMessage(t.Context(), redis.XMessage{ID: "50-2", Values: wireOf(terminalFactsOf(t, control))}))
	controlIntents, controlLogs, controlTransitions := controlWrites.snapshot()
	require.Equal(t, controlIntents, intents, "intent identity and amounts come from the quotes alone")
	require.Equal(t, controlTransitions, transitions)
	require.Len(t, controlLogs, 1)
	diff := differingIndexes(logs[0], controlLogs[0])
	require.Len(t, diff, 1, "the stored row differs from the control only in its endpoint")
	require.Equal(t, "pack_service", logs[0][diff[0]])
	require.Equal(t, "chat.completions", controlLogs[0][diff[0]])
}

// A receipt that disagrees with the committed facts parks before any write.
func TestPackServiceReceiptTamperedOnTheWireParks(t *testing.T) {
	hop := packServiceProducerEvent(t)
	c, writes := newPackServiceDelivery(t, hop)
	wire := wireOf(terminalFactsOf(t, hop))
	wire["pack_service"] = strings.Replace(packServiceReceipt, `"checked/match"`, `"checked/no-match"`, 1)
	require.ErrorIs(t, c.processMessage(t.Context(), redis.XMessage{ID: "51-1", Values: wire}), errTerminalFactsDivergent)
	intents, logs, transitions := writes.snapshot()
	require.Empty(t, intents)
	require.Empty(t, logs)
	require.Zero(t, transitions)
}

// Recovery after a lost publication delivers the hop once, from the stored receipt.
func TestPackServiceReceiptRecoversOnceFromFacts(t *testing.T) {
	hop := packServiceProducerEvent(t)
	c, writes := newPackServiceDelivery(t, hop)
	require.NoError(t, c.recoverAdmission(t.Context(), recoveryFactOf(t, hop, terminalFactsOf(t, hop))))
	intents, logs, transitions := writes.snapshot()
	require.Len(t, intents, 1)
	require.Len(t, logs, 1)
	require.Equal(t, 1, transitions)

	control := packServiceControlEvent()
	cControl, controlWrites := newPackServiceDelivery(t, control)
	require.NoError(t, cControl.recoverAdmission(t.Context(), recoveryFactOf(t, control, terminalFactsOf(t, control))))
	controlIntents, controlLogs, _ := controlWrites.snapshot()
	require.Equal(t, controlIntents, intents, "recovery charges the quotes once; the receipt adds no debit")
	require.Len(t, differingIndexes(logs[0], controlLogs[0]), 1, "only the endpoint column differs")
	for _, arg := range append(intents[0], logs[0]...) {
		require.NotContains(t, fmt.Sprint(arg), "checked/match")
	}
}
