package cli

// Bookkeeping limits of the stream tool gate: what the request context's
// own deadline does to a held run, how many times one frame removes a
// content block index, how much of an upstream-declared tool name leaves
// the gate in a log attribute, and which labels the per-tool denial
// counter may take.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// TestMessagesNative_ToolGateReaderStreamDeadlineDiscardsHeldRun pins
// the deadline case of the fail-open rule: the request context also dies
// of DeadlineExceeded when the stream's maximum duration passes, while
// the client is still attached — so the held run discards and reports
// like at any other end the client witnesses. Only the client's
// departure releases (TestMessagesNative_ToolGateReaderRequestCancelReleasesHeldRun).
func TestMessagesNative_ToolGateReaderStreamDeadlineDiscardsHeldRun(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	log, logs := ccLogger()
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	g := newNativeToolGateReader(ctx, strings.NewReader(ccMsgStartFrame+ccCalcStartFrame+ccCalcDeltaFrame), engine, "org-1", "*")
	g.log = log
	before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardTerminalInRun)

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, marker := range []string{"calculator", "toolu_2", "input_json_delta"} {
		if strings.Contains(string(out), marker) {
			t.Fatalf("a held run must not release on a request-context deadline (%q found):\n%s", marker, out)
		}
	}
	ccAssertDiscardReported(t, logs, "calculator", nativeDiscardTerminalInRun,
		ccDiscardCount()-before, ccDiscardValue(nativeDiscardTerminalInRun)-beforeReason)
}

// TestMessagesNative_ToolGateReaderUnreadableDeclarationRemovesIndexOnce
// pins the removal ledger: an undecodable frame that still declares a
// tool_use at the held run's own index refuses through the run's discard
// and through the declaration's own refusal, yet removes that index once
// — a later frame at raw index 2 renumbers to 1, not to 0.
func TestMessagesNative_ToolGateReaderUnreadableDeclarationRemovesIndexOnce(t *testing.T) {
	g, _ := ccGateWithLog(ccMsgStartFrame+
		ccFrame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`)+
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":"tool_use","note":"UNREADABLE-DELTA"}`)+
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":2,"note":"LATER-FRAME"}`)+
		ccDeltaFrame+ccStopFrame, denyTool("bash"))

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("read: %v", err)
	}
	ccAssertDecodeFailSwallowed(t, out, "UNREADABLE-DELTA")
	if len(g.removedIdx) != 1 || g.removedIdx[0] != 1 || g.removedCnt != 1 {
		t.Fatalf("one frame must remove index 1 once: ledger %v, removals %d", g.removedIdx, g.removedCnt)
	}
	if !strings.Contains(string(out), `"index":1,"note":"LATER-FRAME"`) {
		t.Fatalf("the raw-2 frame must renumber past exactly one removal (to 1):\n%s", out)
	}
	if strings.Contains(string(out), `"index":0,"note":"LATER-FRAME"`) {
		t.Fatalf("the raw-2 frame must not renumber past the removal twice (to 0):\n%s", out)
	}
}

// TestMessagesNative_ToolGateNameLabel pins the label cut itself: a name
// within the bound passes unchanged, a longer one keeps its first bytes
// whole-rune and gains the cut marker.
func TestMessagesNative_ToolGateNameLabel(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"short name", "calculator", "calculator"},
		{"name at the bound", strings.Repeat("n", nativeNameLabelBound), strings.Repeat("n", nativeNameLabelBound)},
		{"name one byte past the bound", strings.Repeat("n", nativeNameLabelBound+1), strings.Repeat("n", nativeNameLabelBound) + nativeNameLabelCut},
		{"64 KiB name", strings.Repeat("n", 64<<10), strings.Repeat("n", nativeNameLabelBound) + nativeNameLabelCut},
		{"multi-byte name whose bound splits a rune", strings.Repeat("€", 100), strings.Repeat("€", 21) + nativeNameLabelCut},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeNameLabel(tc.in); got != tc.want {
				t.Fatalf("nativeNameLabel(%d bytes) = %q (%d bytes), want %q (%d bytes)",
					len(tc.in), got, len(got), tc.want, len(tc.want))
			}
		})
	}
}

// ccDeniedToolLabels returns the tool label of every per-tool denial
// counter series of org.
func ccDeniedToolLabels(t *testing.T, org string) []string {
	t.Helper()
	var labels []string
	ch := make(chan prometheus.Metric)
	go func() {
		metrics.ToolPolicyDeniedTotal.Collect(ch)
		close(ch)
	}()
	for metric := range ch {
		var m dto.Metric
		if err := metric.Write(&m); err != nil {
			t.Fatalf("read a denied-counter metric: %v", err)
		}
		var orgID, tool string
		for _, label := range m.Label {
			switch label.GetName() {
			case "org_id":
				orgID = label.GetValue()
			case "tool":
				tool = label.GetValue()
			}
		}
		if orgID == org {
			labels = append(labels, tool)
		}
	}
	return labels
}

// ccAssertSeriesBound pins what a refusal added to the per-tool denial
// counter: no series beyond want (the registry is compared before and
// after), so a wire-derived name never labels one.
func ccAssertSeriesBound(t *testing.T, before, after []string, want string) {
	t.Helper()
	var added []string
	for _, label := range after {
		known := false
		for _, old := range before {
			known = known || old == label
		}
		if !known {
			added = append(added, label)
		}
	}
	for _, label := range added {
		if label != want {
			t.Fatalf("a wire-derived name must not become a counter label; new series %q besides %q", added, want)
		}
	}
}

// TestMessagesNative_ToolGateDeniedLabelDomain pins the per-tool denial
// counter's label domain on both surfaces (the stream gate and the
// buffered filter): a decided denial is labelled by its row's pattern, a
// refusal that no row's pattern labels by one fixed bucket, and a wire
// name never labels a series. Each case reads the registry before and
// after its gate, so the bound is observed.
func TestMessagesNative_ToolGateDeniedLabelDomain(t *testing.T) {
	const org = "org-1"
	run := func(idx int, name, partial string) string {
		return ccFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_%d","name":%q,"input":{}}}`, idx, idx, name)) +
			ccFrame("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%q}}`, idx, partial)) +
			ccFrame("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
	}
	declared := func(idx int, name string) string {
		return ccFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d.0,"content_block":{"type":"tool_use","id":"toolu_%d","name":%q}}`, idx, idx, name))
	}
	blocks := func(names []string, input string) (out []json.RawMessage) {
		for i, name := range names {
			out = append(out, json.RawMessage(fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":%q,"input":%s}`, i, name, input)))
		}
		return out
	}
	overStream := func(t *testing.T, policy toolpolicy.Policy, frames string) {
		t.Helper()
		g, _ := ccGateWithLog(ccMsgStartFrame+frames+ccDeltaFrame+ccStopFrame, policy)
		if _, err := io.ReadAll(g); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	overReply := func(t *testing.T, policy toolpolicy.Policy, blocks []json.RawMessage) {
		t.Helper()
		kept, _, _, err := gateWith(policy).filterNativeBlocks(context.Background(), org, "a", blocks)
		if err != nil || len(kept) != 0 {
			t.Fatalf("every block must be refused: kept %d, err %v", len(kept), err)
		}
	}
	bound := func(t *testing.T, want string, refuse func(t *testing.T)) float64 {
		t.Helper()
		valueBefore := ccDeniedValue(want)
		before := ccDeniedToolLabels(t, org)
		refuse(t)
		ccAssertSeriesBound(t, before, ccDeniedToolLabels(t, org), want)
		return ccDeniedValue(want) - valueBefore
	}
	names := []string{"synthetic-alpha", "synthetic-beta", "synthetic-gamma"}
	var unreadable string
	for i, name := range names {
		unreadable += declared(i, name)
	}
	var wildcard string
	for i, name := range names {
		wildcard += run(i, name, `{"k":"v"}`)
	}

	cases := []struct {
		name   string
		want   string
		count  float64
		refuse func(t *testing.T)
	}{
		{"unreadable declarations share one bucket", nativeLabelUnreadable, 3, func(t *testing.T) {
			t.Helper()
			overStream(t, denyTool("bash"), unreadable)
		}},
		{"wildcard deny row labels by its pattern, stream", "synthetic-*", 3, func(t *testing.T) {
			t.Helper()
			overStream(t, denyTool("synthetic-*"), wildcard)
		}},
		{"wildcard deny row labels by its pattern, buffered reply", "synthetic-*", 3, func(t *testing.T) {
			t.Helper()
			overReply(t, denyTool("synthetic-*"), blocks(names, `{}`))
		}},
		{"declared-args guard labels one bucket, stream", nativeLabelArgsGuard, 1, func(t *testing.T) {
			t.Helper()
			overStream(t, sseArgsDenyRow("calculator", "SECRET-TOKEN"), run(0, "calculator", `{"expr":"SECRET-TOKEN"}`))
		}},
		{"declared-args guard labels one bucket, buffered reply", nativeLabelArgsGuard, 1, func(t *testing.T) {
			t.Helper()
			overReply(t, sseArgsDenyRow("calculator", "SECRET-TOKEN"), blocks([]string{"calculator"}, `{"expr":"SECRET-TOKEN"}`))
		}},
		{"exact deny row control keeps the tool's own name", "bash", 1, func(t *testing.T) {
			t.Helper()
			overStream(t, denyTool("bash"), run(0, "bash", `{"cmd":"true"}`))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if d := bound(t, tc.want, tc.refuse); d != tc.count {
				t.Fatalf("the refusals must count %v under %q, got %v", tc.count, tc.want, d)
			}
		})
	}
}

// TestMessagesNative_ToolGateReaderUnreadableNameLabelBounded pins the two
// reports of an unreadable declaration: its tool name reaches the Warn
// line cut to the label bound, and the per-tool counter takes no wire
// name at all (one fixed bucket).
func TestMessagesNative_ToolGateReaderUnreadableNameLabelBounded(t *testing.T) {
	bigName := strings.Repeat("n", 64<<10)
	want := strings.Repeat("n", nativeNameLabelBound) + nativeNameLabelCut
	before := ccDeniedValue(nativeLabelUnreadable)
	g, logs := ccGateWithLog(ccMsgStartFrame+
		ccFrame("content_block_start", `{"type":"content_block_start","index":1.0,"content_block":{"type":"tool_use","id":"toolu_1","name":"`+bigName+`"}}`)+
		ccDeltaFrame+ccStopFrame, denyTool("bash"))

	if _, err := io.ReadAll(g); err != nil {
		t.Fatalf("read: %v", err)
	}
	if d := ccDeniedValue(nativeLabelUnreadable) - before; d != 1 {
		t.Fatalf("the refusal must count exactly once under the fixed bucket, got %v", d)
	}
	for _, label := range ccDeniedToolLabels(t, "org-1") {
		if len(label) > nativeNameLabelBound+len(nativeNameLabelCut) || label == want {
			t.Fatalf("no denial counter label may exceed the label bound or be a name the gate could not read, got %q", label)
		}
	}
	warns := logs.lines("native tool gate dropped an unreadable tool_use declaration")
	if len(warns) != 1 || warns[0].attrs["tool"] != want {
		t.Fatalf("the Warn must name the tool under the bounded label, got %+v", warns)
	}
}

// TestMessagesNative_ToolGateReaderDiscardNamesToolBounded pins the log
// attribute of a discarded held run: the run's declared name, which no
// deny row matched, reaches the Warn line cut to the label bound.
func TestMessagesNative_ToolGateReaderDiscardNamesToolBounded(t *testing.T) {
	want := strings.Repeat("w", nativeNameLabelBound) + nativeNameLabelCut
	g, logs := ccGateWithLog(ccMsgStartFrame+
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_long","name":"`+strings.Repeat("w", 300)+`","input":{}}}`)+
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":"tool_use","note":"UNREADABLE-DELTA"}`)+
		ccDeltaFrame+ccStopFrame, denyTool("bash"))

	if _, err := io.ReadAll(g); err != nil {
		t.Fatalf("read: %v", err)
	}
	warns := logs.lines("native tool gate discarded a held tool_use")
	if len(warns) != 1 || warns[0].attrs["tool"] != want {
		t.Fatalf("the discard Warn must name the tool under the bounded label, got %+v", warns)
	}
}
