package cli

// Bookkeeping limits of the stream tool gate: what the request context's
// own deadline does to a held run, how many times one frame removes a
// content block index, and how much of an upstream-declared tool name
// leaves the gate in a log attribute or a metric label.

import (
	"context"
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

// ccDeniedToolLabels returns every tool label the per-tool denial
// counter holds.
func ccDeniedToolLabels(t *testing.T) []string {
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
		for _, label := range m.Label {
			if label.GetName() == "tool" {
				labels = append(labels, label.GetValue())
			}
		}
	}
	return labels
}

// TestMessagesNative_ToolGateReaderUnreadableNameLabelBounded pins the
// only wire-origin name no policy row bounds: an unreadable declaration's
// tool name reaches the per-tool counter and the Warn line cut to the
// label bound.
func TestMessagesNative_ToolGateReaderUnreadableNameLabelBounded(t *testing.T) {
	bigName := strings.Repeat("n", 64<<10)
	want := strings.Repeat("n", nativeNameLabelBound) + nativeNameLabelCut
	before := ccDeniedValue(want)
	g, logs := ccGateWithLog(ccMsgStartFrame+
		ccFrame("content_block_start", `{"type":"content_block_start","index":1.0,"content_block":{"type":"tool_use","id":"toolu_1","name":"`+bigName+`"}}`)+
		ccDeltaFrame+ccStopFrame, denyTool("bash"))

	if _, err := io.ReadAll(g); err != nil {
		t.Fatalf("read: %v", err)
	}
	if d := ccDeniedValue(want) - before; d != 1 {
		t.Fatalf("the refusal must count exactly once under the bounded label, got %v", d)
	}
	for _, label := range ccDeniedToolLabels(t) {
		if len(label) > nativeNameLabelBound+len(nativeNameLabelCut) {
			t.Fatalf("no denial counter label may exceed the label bound, got %d bytes", len(label))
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
