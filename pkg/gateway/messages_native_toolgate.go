package cli

// TOOL-02 native twin: tool-use gating on the Anthropic-native Messages
// surface (docs/clients/claude-code.md). The chat surface strips denied
// tool_calls (toolgate.go); this file applies the same org policy to the
// native wire, where the model declares tool_use content blocks:
//
//   - JSON surface (messagesNativeJSON): denied tool_use blocks are
//     removed from content, and a "tool_use" stop_reason whose every call
//     was denied or dropped is rewritten to "end_turn" so a client tool
//     loop is never stranded. Nothing removed → byte identity, up to the
//     SSE surface's immediate comment delivery noted below. A removal
//     the filter cannot re-encode withholds the whole reply (the caller
//     answers with the policy-deny envelope): the original body still
//     carries the removed block and is never released. An upstream reply
//     the gate cannot decode is withheld as an upstream failure (502): the
//     policy never saw a message it could refuse, so it must not read as
//     a policy block.
//   - SSE surface (messagesNativeStream): a frame-level gate sits between
//     the upstream body and the terminal-hold relay. A denied block's
//     frames are suppressed whole (the client never sees one byte), the
//     content_block indices of everything after the removal point are
//     renumbered so the visible stream stays contiguous, and the
//     message_delta stop_reason is rewritten under the same all-denied
//     rule. An allowed tool_use is held until content_block_stop, where
//     its accumulated input runs through the same args guard as the chat
//     path (GuardDeclaredArgs) before a single frame is released; a
//     start frame that declares a complete input member is guarded at
//     the declaration itself. Keepalive comment lines deliver
//     immediately (relay parity), so a comment inside a held allowed run
//     reaches the client before that run's later release — byte identity
//     holds for the frame sequence, not for interleaved comments. A
//     block delta or stop named by the event line under a finish payload
//     type is gated under both readings, and a byte order mark opening
//     the stream is dropped first, as client decoders do.
//
// Frame decoding shares the relay's parser rules (apiformat: LF, CRLF and
// lone-CR terminators; the event name falls back to the data payload's
// type member — nativeEventName), and the stream tail follows the relay's
// salvage rule: a cut that lands exactly after a complete data line
// routes that frame before the error propagates. Activation is a live
// property, re-checked on every tool_use declaration via
// Engine.HasResponseGates (deny rows and declared-args rules both count;
// a loader outage fails open), so a policy change lands without a new
// request — chat activateForFrame parity.
//
// The engine decides lazily: until a frame actually declares a tool_use,
// frames pass through after the light declaration scan and delivered-call
// accounting (no gates → no gating; byte identity apart from comment
// timing).
// Failure modes mirror the chat canon: malformed or interleaved frames
// inside an unresolved run DISCARD the run fail-closed (never released
// unchecked, never converted into an allowed call), and a stream that
// ends inside an unresolved run — truncated, idle-watchdog cut, clean —
// discards it the same way. Only a dead REQUEST context fails open
// (D-15: the client is gone) — held allowed frames release through the
// shifted path (a release after earlier removals stays renumbered),
// decided denials stay dropped. A frame whose payload the scan cannot
// read through is never forwarded, whatever event line carries it: a
// block-protocol frame swallows with a held run it broke or under a
// live deny quarantine, and every other case ends the stream.
// Every discard is reported: it warns with the request logger and counts
// on the silent-failure map (place nativeDiscardPlace, reason = the cap
// or protocol class) — a dropped call is a tool invocation the client
// never sees, so it is never silent.
// Ping and unknown event types touch no run state: they cannot orphan a
// held run or slip past a decided denial. Usage accounting is untouched by
// design: the relay's usage comes from message_start/message_delta,
// which the gate never rewrites except the stop_reason member.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/logctx"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// emptyNativeInput is the guard input for a tool_use declared with no
// input member at all.
var emptyNativeInput = []byte("{}")

// errAmbiguousNativeMember names a payload the gate refused because a
// decision-bearing member is spelled more than once (nativeAmbiguous).
var errAmbiguousNativeMember = errors.New("a decision-bearing member is spelled more than once")

// errFoldedNativeMember reports a decision-bearing member spelled once,
// under a case fold: an exact-key read never sees it while the tagged
// decode (and a key-folding client) does.
var errFoldedNativeMember = errors.New("a decision-bearing member is spelled under a case fold only")

// nativeFoldedMember names the first direct member of an object whose key
// folds to one of names without being the exact spelling; "" when there
// is none. The fold is the tagged decode's (Unicode simple folding), so
// every key that decode would accept as name is covered.
func nativeFoldedMember(raw []byte, names ...string) string {
	members, ok := nativeObjectMembers(raw)
	if !ok {
		return ""
	}
	for _, m := range members {
		for _, name := range names {
			if m.key != name && strings.EqualFold(m.key, name) {
				return name
			}
		}
	}
	return ""
}

// Bounded-hold caps: an open allowed run buffers its frames until the
// stop resolves the guard, so the buffering needs its own ceiling — a
// pathological or hostile upstream must not grow gateway memory without
// limit. Anthropic streams tool input token-granular (input_json_delta),
// so a legitimate Claude Code Write/Edit/Bash call arrives as thousands
// of tiny frames: the BYTE caps are the real bound. The frame count only
// ceilings the per-frame slice overhead — no well-formed delta frame is
// under nativeHoldMinFrameBytes, so for parseable traffic the buffered
// bytes cap always binds first (per-frame bytes are already bounded by
// SSEStreamLineLimit at the line reader).
const (
	nativeHoldMaxArgsBytes   = apiformat.SSEStreamLineLimit     // 8 MiB of accumulated input
	nativeHoldMaxFramesBytes = 2 * apiformat.SSEStreamLineLimit // 16 MiB of buffered wire frames
	nativeHoldMinFrameBytes  = 64
	nativeHoldMaxFrames      = nativeHoldMaxFramesBytes / nativeHoldMinFrameBytes // 256 Ki frames
)

// ---- JSON surface ----

// nativeJSONMarshal re-encodes a gated reply. json.Marshal cannot fail on
// members json.Unmarshal just decoded, so the fail-closed exit of
// gateNativeToolUseJSON is unreachable from the wire; the indirection
// exists so a test can prove that exit anyway — a removed block must
// never ride a filter bug back out.
var nativeJSONMarshal = json.Marshal

// nativeUndecodableMsg is the gate's Error line for an upstream reply it
// could not decode under an active policy.
const nativeUndecodableMsg = "native tool policy gate could not decode the upstream reply; withholding it"

// gateNativeToolUseJSON strips tool_use content blocks the org policy
// denies from a buffered native Messages reply. Byte identity is
// preserved when nothing is removed (denials and dropped declarations
// alike); the denied tool names are returned for logging (the per-tool
// metric is the tracking surface). A non-nil error reports a reply the
// caller must withhold, and its class is what the client is told: a
// *nativeDecodeError is an upstream 2xx body the gate could not read (an
// upstream failure); any other error is a removal whose filtered reply
// could not be re-encoded (a policy refusal: the original body still
// carries the block the policy refused). A reply the gate cannot decode
// is never passed through: no deny row can be proven absent from bytes
// the policy never saw.
func (gw *gateway) gateNativeToolUseJSON(ctx context.Context, orgID, subject string, body []byte) (out []byte, denied []string, failed error) {
	if gw.toolPolicies == nil || !gw.toolPolicies.HasResponseGates(ctx, orgID) {
		return body, nil, nil
	}
	doc, blocks, err := nativeMessageBlocks(body)
	if err != nil {
		gw.logNativeUndecodable(ctx, orgID, err)
		return nil, nil, err
	}
	kept, denied, keptTools, err := gw.filterNativeBlocks(ctx, orgID, subject, blocks)
	if err != nil {
		gw.logNativeUndecodable(ctx, orgID, err)
		return nil, denied, err
	}
	if len(kept) == len(blocks) {
		return body, denied, nil // nothing removed: byte identity even under args-gate rows
	}
	out, rerr := nativeFilteredMessage(doc, kept, keptTools)
	if rerr != nil {
		logctx.From(ctx, gw.log).Error("native tool policy filter could not re-encode the gated reply; withholding it",
			"org", orgID, "tools", toolNamesFromDenied(denied), "error", rerr)
		return nil, denied, rerr
	}
	return out, denied, nil
}

// nativeDecodeError names the message member the gate could not decode.
// member is a fixed name safe for the client; err is the decoder's cause,
// which may quote upstream bytes and stays in the gateway log.
type nativeDecodeError struct {
	member string
	err    error
}

func (e *nativeDecodeError) Error() string { return e.member + ": " + e.err.Error() }
func (e *nativeDecodeError) Unwrap() error { return e.err }

// nativeFilteredMessage re-encodes the gated message: the surviving
// blocks replace content and, with no tool_use left alive, a stranded
// "tool_use" stop_reason normalizes to "end_turn".
func nativeFilteredMessage(doc map[string]json.RawMessage, kept []json.RawMessage, keptTools bool) ([]byte, error) {
	content, err := nativeJSONMarshal(kept)
	if err != nil {
		return nil, err
	}
	doc["content"] = content
	if !keptTools {
		nativeStripToolFinish(doc)
	}
	return nativeJSONMarshal(doc)
}

// nativeMessageBlocks decodes the raw message envelope and its content
// block array. An error means the body is not a message the gate can
// read: not a JSON object, a content or stop_reason member spelled more
// than once or under a case fold (the block array is read by the exact
// key, a key-folding client reads the folded one), or a content member
// that is not an array. A missing or null content carries no block and
// decodes cleanly.
func nativeMessageBlocks(body []byte) (doc map[string]json.RawMessage, blocks []json.RawMessage, err error) {
	doc = map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, nil, &nativeDecodeError{member: "message envelope", err: err}
	}
	if doc == nil {
		return nil, nil, &nativeDecodeError{member: "message envelope", err: errors.New("not a JSON object")}
	}
	if nativeAmbiguous(body, "content", "stop_reason") {
		return nil, nil, &nativeDecodeError{member: "message envelope", err: errAmbiguousNativeMember}
	}
	if member := nativeFoldedMember(body, "content", "stop_reason"); member != "" {
		return nil, nil, &nativeDecodeError{member: member, err: errFoldedNativeMember}
	}
	if raw := doc["content"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return nil, nil, &nativeDecodeError{member: "content", err: err}
		}
	}
	return doc, blocks, nil
}

// logNativeUndecodable reports a reply the gate withheld unread: the
// policy could not be applied to it, so it never reaches the client.
func (gw *gateway) logNativeUndecodable(ctx context.Context, orgID string, err error) {
	logctx.From(ctx, gw.log).Error(nativeUndecodableMsg, "org", orgID, "error", err)
}

// nativeStripToolFinish repairs a stranded finish: with every declared
// call denied, a "tool_use" stop_reason would strand the consumer's tool
// loop, so it normalizes to "end_turn" (the SSE twin rewrites the
// message_delta the same way).
func nativeStripToolFinish(doc map[string]json.RawMessage) {
	if reason, _ := nativeStopReason(doc["stop_reason"]); reason == "tool_use" {
		doc["stop_reason"] = json.RawMessage(`"end_turn"`)
	}
}

// nativeDeniedWarn logs the org-scoped enforcement summary once per reply
// (chat parity); empty denials stay silent.
func nativeDeniedWarn(l *slog.Logger, orgID string, denied []string) {
	if len(denied) == 0 {
		return
	}
	l.Warn("tool policy denied native tool_use", "org", orgID, "tools", toolNamesFromDenied(denied))
}

// filterNativeBlocks applies the policy to every content block: denied
// tool_use blocks drop (counted under the deciding row's pattern or a
// fixed bucket, never the wire name), everything else passes. keptTools
// reports whether a tool_use block survived — the stop_reason rewrite must
// not strand a loop that still has a live call. An error names a block the
// gate could not read: the caller withholds the whole reply.
func (gw *gateway) filterNativeBlocks(ctx context.Context, orgID, subject string, blocks []json.RawMessage) (kept []json.RawMessage, denied []string, keptTools bool, err error) {
	kept = make([]json.RawMessage, 0, len(blocks))
	for _, raw := range blocks {
		drop, name, label, isTool, err := gw.nativeBlockAllowed(ctx, orgID, subject, raw)
		if err != nil {
			return nil, denied, false, err
		}
		if drop {
			if name != "" {
				denied = append(denied, name)
			}
			metrics.ToolPolicyDeniedTotal.WithLabelValues(orgID, label).Inc() // label is never empty for a refusal
			continue
		}
		kept = append(kept, raw)
		keptTools = keptTools || isTool
	}
	return kept, denied, keptTools, nil
}

// nativeBlockAllowed runs the decision for one content block. Non-tool_use
// members pass; a nameless tool_use is an ambiguous executable declaration
// and fails closed (chat filterToolCall parity); a named tool_use faces
// the deny decision and the declared-args guard under the same
// server="*" addressing as the chat surface. A block that does not decode
// is an error, never a pass: a tool_use whose name or input the gate
// cannot read cannot be proven allowed. label is the counter label of a
// refusal: the deciding row's pattern, a fixed bucket, or the unreadable
// bucket for a nameless declaration; it is empty when nothing is refused.
func (gw *gateway) nativeBlockAllowed(ctx context.Context, orgID, subject string, raw json.RawMessage) (drop bool, name, label string, isTool bool, err error) {
	var block nativeBlockHead
	if err := json.Unmarshal(raw, &block); err != nil {
		return false, "", "", false, &nativeDecodeError{member: "content block", err: err}
	}
	if nativeAmbiguous(raw, "type", "name", "input") {
		return false, "", "", false, &nativeDecodeError{member: "content block", err: errAmbiguousNativeMember}
	}
	if block.Type != "tool_use" {
		return false, "", "", false, nil
	}
	if block.Name == "" {
		return true, "", nativeLabelUnreadable, true, nil
	}
	if d := gw.toolPolicies.Decide(ctx, orgID, subject, block.Name); d.Action == toolpolicy.ActionDeny {
		return true, block.Name, nativeDecidedLabel(d.Matched), true, nil
	}
	args := block.Input
	if len(args) == 0 {
		args = emptyNativeInput
	}
	if rep := gw.toolPolicies.GuardDeclaredArgs(ctx, orgID, subject, block.Name, args); rep.Denied {
		return true, block.Name, nativeLabelArgsGuard, true, nil
	}
	return false, block.Name, "", true, nil
}

// nativeBlockHead is the policy-visible shape of one content block.
type nativeBlockHead struct {
	Type  string          `json:"type"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// nativeStopReason reads the top-level stop_reason member of a raw
// message body.
func nativeStopReason(raw json.RawMessage) (string, bool) {
	var reason string
	if err := json.Unmarshal(raw, &reason); err != nil {
		return "", false
	}
	return reason, true
}

// ---- SSE surface ----

// nativeToolRun is one open ALLOWED tool_use content block: from its
// content_block_start until its content_block_stop the gate holds every
// frame of the run, then releases it after the args guard passed over
// the complete input. args accumulates the input_json_delta partials;
// startInput keeps the start frame's declared input member (the guard
// input when no deltas arrive). framesLen tracks the buffered frame
// bytes for the bounded-hold caps.
type nativeToolRun struct {
	rawIdx     int
	name       string
	frames     [][]byte     // buffered wire frames (start + deltas + stop), verbatim
	framesLen  int          // total bytes buffered in frames
	args       bytes.Buffer // accumulated input_json_delta partials
	startInput []byte       // the start frame's declared input (may be empty)
}

// nativeToolGateReader is the SSE-surface tool gate for the native
// Messages relay: an io.Reader over the (idle-wrapped) upstream body that
// emits gated frames to relayAnthropicSSE. Until a frame declares a
// tool_use, bytes pass through untouched; once the gate activates, frames
// are routed per event type. The relay downstream keeps its own parser,
// terminal hold and accounting — this reader only transforms the frame
// stream.
type nativeToolGateReader struct {
	src     *apiformat.SSELineReader
	frames  apiformat.SSEFrameBuffer
	engine  *toolpolicy.Engine
	orgID   string
	subject string
	// log reports fail-closed discards; the stream relay installs its
	// request logger so a dropped tool call correlates with its ledger
	// event.
	log *slog.Logger
	// ctx is the REQUEST context (the client's lifetime): only its death —
	// the client is gone — fails the surface open (D-15), as the chat SSE
	// gate pins it. The idle watchdog cancels a separate stream context,
	// so its cancel reaches the gate as an ordinary upstream end and an
	// unresolved run discards fail-closed instead of releasing unguarded
	// into a stream the client is still reading.
	ctx    context.Context
	out    []byte // gated frames awaiting Read
	eofErr error  // set once the upstream ended (latched)
	// stopErr latches a gate-initiated fail-closed stream end (a bounded
	// gate structure tripped): the next pull ends the stream with it.
	stopErr error
	// opened reports that the stream's first line was read: only that line
	// can carry the byte order mark a client decoder drops (readLine).
	opened bool

	active bool // response gates confirmed for this org: frames are routed
	// removedIdx lists the raw wire indices of every removed tool_use
	// block, ascending: a frame's visible index is its raw index minus the
	// removals BELOW it, so only blocks after a removal point shift. It
	// holds at most quarantineMax indices (noteRemovedIndex).
	removedIdx []int
	hold       *nativeToolRun
	// pendingDeny quarantines the wire indices of decided-deny runs until
	// their content_block_stop arrives: their deltas and stops swallow
	// without buffering, and a re-declared index cannot resurrect a
	// decided denial. The map is never cleared before the stream ends —
	// an event the gate alone read as the response's end would otherwise
	// release a decided denial's later frames into a stream the relay is
	// still delivering. An upstream that never stops the runs it declares
	// would grow it without limit, so it holds at most quarantineMax live
	// indices; a denial past the cap ends the stream fail-closed. Past a
	// stop the removal ledger (removedIdx) carries the swallow.
	// quarantineMax is the shared per-stream tracking bound of the
	// quarantine and of removedIdx.
	pendingDeny   map[int]bool
	quarantineMax int
	// holdMaxFrames is the frame-count ceiling of one held run: the
	// constructor sets the package cap, and a test lowers it to reach the
	// count edge with a small fixture.
	holdMaxFrames int
	removedCnt    int // tool_use blocks removed (denied or discarded)
	keptCnt       int // tool_use blocks that survived
}

// errNativeUntrackable ends the gate's stream once it can no longer track
// what it must withhold or renumber: nothing of the response may stream
// past that point.
var errNativeUntrackable = errors.New("native tool gate: ended the stream fail-closed")

// newNativeToolGateReader wraps src for the native stream relay. Discards
// log to the default logger until the relay installs its request logger.
func newNativeToolGateReader(ctx context.Context, src io.Reader, engine *toolpolicy.Engine, orgID, subject string) *nativeToolGateReader {
	return &nativeToolGateReader{
		src:    apiformat.NewSSELineReader(bufio.NewReader(src), apiformat.SSEStreamLineLimit),
		engine: engine, orgID: orgID, subject: subject, ctx: ctx, log: slog.Default(),

		quarantineMax: nativeHoldMaxFrames,
		holdMaxFrames: nativeHoldMaxFrames,
	}
}

// Read returns gated bytes, pulling and transforming upstream frames as
// needed. An error ends the stream (EOF for a clean end).
func (g *nativeToolGateReader) Read(p []byte) (int, error) {
	for len(g.out) == 0 {
		if g.eofErr != nil {
			return 0, g.eofErr
		}
		if err := g.pull(); err != nil {
			g.eofErr = err
			if len(g.out) == 0 {
				return 0, err
			}
			break
		}
	}
	n := copy(p, g.out)
	g.out = g.out[n:]
	return n, nil
}

// pull reads and routes one upstream frame, or ends the stream: a clean
// end, a cut, or a latched gate stop propagates the error to the relay
// (which owns the torn-tail and terminal synthesis), after the gate
// settles its hold and tail. A nil frame with a nil error is a comment
// line that already forwarded itself — pull returns without routing so
// Read can flush the fresh bytes instead of blocking on the next
// upstream line.
func (g *nativeToolGateReader) pull() error {
	frame, err := g.nextFrame()
	if err == nil {
		if frame == nil {
			return nil // comment yielded: Read flushes g.out now
		}
		g.route(frame)
		frame = nil // a latched gate stop ends at a frame boundary: nothing trails it
		err = g.stopErr
	}
	if err != nil {
		g.endStream(frame, err)
	}
	return err
}

// endStream settles the gate at an upstream end: the tail salvage runs
// first, then the open hold resolves per settleEnd.
func (g *nativeToolGateReader) endStream(trailing []byte, err error) {
	if g.salvagesTail(trailing, err) {
		g.route(append(g.frames.Take(), '\r', '\n'))
	}
	g.settleEnd(trailing)
}

// salvagesTail reports whether an upstream end may still route the held
// frame: a boundary-aligned cut (empty trailing partial, not an oversized
// line) whose buffered lines are a decodable event missing only its
// separator — the relay's salvage rule, mirrored so a denial decided at
// the stream's last instant still holds (the relay would have dispatched
// that frame un-gated).
func (g *nativeToolGateReader) salvagesTail(trailing []byte, err error) bool {
	return err != nil && !errors.Is(err, apiformat.ErrSSELineLimit) && len(trailing) == 0 && g.frames.Salvageable()
}

// settleEnd resolves the open hold at an upstream end and forwards the
// trailing partial. A request context that died because the client is
// gone fails open (D-15): an allowed run's frames release through the
// shifted path and decided denials still drop. With the client attached
// — a clean end, a cut, the idle watchdog, the stream's own duration
// limit — an unresolved run DISCARDS fail-closed and reports it: its
// input was never guardable, and a released start frame would hand the
// client the wire's empty "{ }" input placeholder or a truncated
// document as if it were the model's call. The trailing partial forwards
// raw only when nothing was held (the relay owns torn-tail withholding
// and terminal synthesis).
func (g *nativeToolGateReader) settleEnd(trailing []byte) {
	if g.clientGone() {
		if g.hold != nil {
			g.releaseRun(g.hold) // D-15: held allowed frames release, index-mapped
		}
		g.hold = nil
		g.pendingDeny = nil
		g.forward(trailing)
		return
	}
	if g.hold != nil {
		g.discardHold(nativeDiscardTerminalInRun) // the stream ended before the block stopped
		return
	}
	g.forward(trailing)
}

// clientGone reports whether the request context died because the client
// went away. A deadline is not that: the request's duration limit also
// expires while the client is still attached and reading, so a held run
// must discard there like at any other end the client witnesses.
func (g *nativeToolGateReader) clientGone() bool {
	err := g.ctx.Err()
	return err != nil && !errors.Is(err, context.DeadlineExceeded)
}

// nextFrame assembles the next complete upstream event (verbatim lines
// plus the separator); a comment line forwards itself and reports a nil
// frame so the caller yields to Read at once. At the stream's end the
// held frame lines stay
// buffered for the tail router's salvage probe, and only the unterminated
// trailing partial is reported, so the gate can tell a boundary-aligned
// end (empty partial) from a cut mid-line.
func (g *nativeToolGateReader) nextFrame() ([]byte, error) {
	for {
		line, err := g.readLine()
		if err == nil {
			if apiformat.SSECommentLine(line) {
				// Keepalive comments ride no event: forward and yield at
				// once (relay deliverLine parity) — a completed comment
				// reaches the client even while the upstream stalls
				// before its next line, a trailing comment survives a
				// clean end, and g.out stays bounded because control
				// returns to Read after every comment line.
				g.forward(line)
				return nil, nil
			}
			blank, overflow := g.frames.Add(line, apiformat.SSEStreamLineLimit)
			if overflow {
				g.frames.Take() // drop the oversized held frame
				return nil, apiformat.ErrSSELineLimit
			}
			if blank {
				// The separator line itself is not buffered (see
				// SSEFrameBuffer.Add): compose it verbatim so LF, CRLF
				// and CR upstreams all stay byte-identical.
				return closeNativeRecord(g.frames.Take(), line), nil
			}
			continue
		}
		return line, err // trailing partial (nil at a boundary-aligned end)
	}
}

// nativeBOM is the optional UTF-8 byte order mark.
var nativeBOM = []byte{0xEF, 0xBB, 0xBF}

// readLine reads the next upstream line. The stream's first line loses a
// leading byte order mark: client decoders drop one that opens the stream,
// so left in place it would hide that record's first field from the gate
// and the relay while the client still read it.
func (g *nativeToolGateReader) readLine() ([]byte, error) {
	line, err := g.src.ReadLine()
	if !g.opened {
		g.opened = true
		line = bytes.TrimPrefix(line, nativeBOM)
	}
	return line, err
}

// route dispatches one frame. While inactive, every frame is scanned for
// a tool_use declaration (decoded member values, so escaped spellings
// cannot hide one); a declaration re-queries the org's response gates, so
// a policy change lands mid-stream without a new request (chat
// activateForFrame parity) and an org with no gates passes everything
// verbatim.
func (g *nativeToolGateReader) route(frame []byte) {
	ev, hasData := parseNativeSSEFrame(frame)
	if !g.active && !g.activate(frame, ev, hasData) {
		return
	}
	if nativeTypeAmbiguous([]byte(ev.Data)) {
		g.ambiguousType(frame, ev)
		return
	}
	g.gateRouted(frame, ev)
}

// activate applies the inactive gate to one frame and reports whether the
// gate must route it: a frame that declares no tool_use, or declares one
// under an org with no response gates, forwards verbatim.
func (g *nativeToolGateReader) activate(frame []byte, ev apiformat.SSEEvent, hasData bool) bool {
	if !hasData || !declaresNativeToolUse([]byte(ev.Data)) || !g.applicable() {
		g.forward(frame)
		if hasData {
			g.countDeliveredStart([]byte(ev.Data))
		}
		return false
	}
	g.active = true
	return true
}

// ambiguousType handles a payload that spells its type member more than
// once with differing values: two readings of the event, neither gated
// under. On an end event the relay ends its drain at this line, so the end
// forwards and an open run resolves fail-closed.
func (g *nativeToolGateReader) ambiguousType(frame []byte, ev apiformat.SSEEvent) {
	if name := nativeEventName(ev); (name == "message_stop" || name == "error") && nativeReadsNoToolUseBlock([]byte(ev.Data)) {
		g.endProtocolFrame(frame, []byte(ev.Data))
		return
	}
	g.protocolViolation(frame, []byte(ev.Data))
}

// nativeBlockLine names the block events whose event line is read as
// carrying a run's frames by index: content_block_delta and
// content_block_stop.
var nativeBlockLine = map[string]bool{"content_block_delta": true, "content_block_stop": true}

// gateRouted gates one frame under the name it is read as (nativeRoutedName).
// A block delta or stop named by the event line under a payload type that
// names the finish has two executable readings: a client dispatching on the
// event line reads the block index and input, one dispatching on the
// payload type reads the finish. Such a frame is gated under both readings
// whenever a spelling of its index names a block; a finish that names
// none keeps the finish path alone.
func (g *nativeToolGateReader) gateRouted(frame []byte, ev apiformat.SSEEvent) {
	payload := []byte(ev.Data)
	line, name := nativeEventName(ev), nativeRoutedName(ev)
	if line == name || !nativeBlockLine[line] || name != "message_delta" || !nativeNamesBlock(payload) {
		g.gateFrame(frame, name, payload)
		return
	}
	g.gateBothReadings(frame, line, name, payload)
}

// gateBothReadings gates a block delta or stop named by the event line
// under the finish type. The block reading runs first, so a decided
// denial's frame never rides the finish reading past the quarantine or the
// removal ledger; the frame that reading releases then takes the finish
// reading, the stranded-finish repair included.
func (g *nativeToolGateReader) gateBothReadings(frame []byte, line, name string, payload []byte) {
	before, held := len(g.out), g.hold
	g.gateFrame(frame, line, payload)
	if heldOwnFrame(held, payload) {
		return // the frame joined the held run or resolved it: the run's release is the whole answer
	}
	released := g.takeReleased(before)
	if released == nil {
		return
	}
	reread, _ := parseNativeSSEFrame(released)
	g.gateFrame(released, name, []byte(reread.Data))
}

// heldOwnFrame reports whether a frame is the run held before its block
// reading as that run's own: its index, spelled once under any casing,
// decodes to the run's. The block reading then buffered it into the run or
// resolved the run at it, and re-reading everything that released as one
// finish frame would end the stream over the run's own frames.
func heldOwnFrame(held *nativeToolRun, payload []byte) bool {
	idx, ok := nativeDecodedIndex(payload)
	return held != nil && ok && held.rawIdx == idx
}

// takeReleased returns a copy of the bytes routed since before and removes
// them from the output again, so another reading can gate them; nil when
// nothing was released.
func (g *nativeToolGateReader) takeReleased(before int) []byte {
	if len(g.out) <= before {
		return nil
	}
	released := append([]byte(nil), g.out[before:]...)
	g.out = g.out[:before]
	return released
}

// nativePayloadRoutedEvents are the protocol events the gate routes by
// the payload's type member. The events that end a response
// (message_stop, error) are deliberately absent: see nativeRoutedName.
var nativePayloadRoutedEvents = map[string]bool{
	"content_block_start": true, "content_block_delta": true, "content_block_stop": true,
	"message_delta": true,
}

// nativeRoutedName resolves the name a frame is gated under. A frame
// whose event line and payload type disagree is gated by the MORE
// executable reading. On a content_block_start event line that is the
// event line for a payload that declares a tool_use block start
// (declaresToolUseBlockStart): only the start path decides a declaration,
// so such a frame must not ride the path of another block-protocol event
// its payload type names. Every other frame goes by its payload type — a
// client dispatching on the payload type would execute a tool_use the
// event line calls a ping, so the denial must see it. The response's end
// events are the exception: they are classified exactly as the relay
// classifies them (nativeEventName, the event field first), because only
// those end the relay's drain. A frame the gate alone read as the end
// would settle the gate for a stream the relay keeps delivering. A block
// delta or stop named by the event line under the finish type is gated
// under both readings (gateRouted).
func nativeRoutedName(ev apiformat.SSEEvent) string {
	if name := nativeEventName(ev); name == "content_block_start" && declaresToolUseBlockStart([]byte(ev.Data)) {
		return name // the event line names a tool_use block start: only the start path decides it
	}
	payloadType := nativePayloadType([]byte(ev.Data))
	if nativePayloadRoutedEvents[payloadType] {
		return payloadType
	}
	return nativeEventName(ev)
}

// declaresToolUseBlockStart reports whether a payload riding a
// content_block_start event line must take the start path: the activation
// scan counts it as declaring, and the typed block decode does not read it
// as a block of another type. That is a tool_use block the decode reads,
// or a payload the gate cannot decode as a block start at all (fail
// closed; the start path then separates a readable payload that names no
// tool_use block, see protocolViolation). The scan counts any "tool_use"
// string, so a block of another
// type — a text block reading "tool_use", or a finish whose stop_reason is
// tool_use — declares nothing here and keeps the path its payload type
// names, finish repair and discard reason included.
func declaresToolUseBlockStart(payload []byte) bool {
	if !declaresNativeToolUse(payload) {
		return false
	}
	var doc nativeBlockStart
	return json.Unmarshal(payload, &doc) != nil || doc.Block.Type == "tool_use"
}

// nativePayloadType reads a payload's top-level type member; "" when the
// payload does not decode or the member is not a string.
func nativePayloadType(payload []byte) string {
	var doc struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &doc) != nil {
		return ""
	}
	return doc.Type
}

// countDeliveredStart keeps call accounting truthful for frames that
// streamed past an inactive gate: a tool_use start forwarded verbatim is
// a call the client really received, so a later denial of another call
// must not strand the tool loop with a rewritten end_turn.
func (g *nativeToolGateReader) countDeliveredStart(payload []byte) {
	var doc nativeBlockStart
	if json.Unmarshal(payload, &doc) != nil || doc.Block.Type != "tool_use" {
		return
	}
	g.keptCnt++
}

// applicable reports whether the org's policy state gates this stream.
// A loader outage reports no gates (fail open).
func (g *nativeToolGateReader) applicable() bool {
	return g.engine != nil && g.engine.HasResponseGates(g.ctx, g.orgID)
}

// gateFrame routes an active frame by event name. Ping and unknown event
// types never touch gate state.
func (g *nativeToolGateReader) gateFrame(frame []byte, name string, payload []byte) {
	switch name {
	case "content_block_start":
		g.blockStart(frame, payload)
	case "content_block_delta":
		g.blockDelta(frame, payload)
	case "content_block_stop":
		g.blockStop(frame, payload)
	case "message_delta":
		g.messageDelta(frame, payload)
	case "message_stop", "error":
		g.endProtocolFrame(frame, payload)
	default:
		g.passthroughFrame(frame, payload)
	}
}

// protocolViolation handles a block-protocol frame whose payload does
// not parse. A live quarantine swallows first — a decided deny's
// trailing frames may not ride a parse failure past the decision. With
// an open held run the frame has just forced that run's fail-closed
// discard, so it swallows with the run it broke: its own decode failed,
// so neither its index nor its payload is trustworthy, and surfacing it
// headless (index-mapped or not) could only desynchronize the client's
// block sequence. A frame that still declares a tool_use is refused on
// its own, held or not (JSON-surface parity: a block the gate cannot
// read is never proven allowed), so its trailing frames swallow too.
// Past those swallows, a violation forwards only when the scan read the
// payload through: one it could not read ends the stream
// (unreadFrameEnds) instead of reaching a lenient client decoder. A
// payload the gate reads member by member that names no tool_use block
// is no declaration whatever "tool_use" string it carries, so it is
// never refused as one.
func (g *nativeToolGateReader) protocolViolation(frame []byte, payload []byte) {
	if g.quarantinedJunk(payload) {
		return
	}
	held := g.hold != nil // captured before the discard drops the hold; the raw index itself is signed, so it cannot double as an open-flag
	g.discardHold(nativeDiscardMalformed)
	if !nativeReadsNoToolUseBlock(payload) && g.dropUnreadableToolUse(payload) {
		return // the triggering frame swallows whole with the run it broke
	}
	if held {
		return
	}
	if g.unreadFrameEnds(payload) {
		return
	}
	if g.namesRemovedIndex(payload) {
		return // a frame naming a removed run under any index spelling is that run's
	}
	g.emitShifted(frame, payload)
}

// namesRemovedIndex reports whether a spelling of a payload's index member
// names a removed run; see indexRemoved.
func (g *nativeToolGateReader) namesRemovedIndex(payload []byte) bool {
	for _, value := range nativeIndexValues(payload) {
		if idx, readable := nativeIntMember(value); readable && g.indexRemoved(idx) {
			return true
		}
	}
	return false
}

// dropUnreadableToolUse fails closed on an undecodable frame whose
// payload still declares a tool_use (a "tool_use" string value the scan
// decoded — an unreadable name reaches the Warn line cut to a bounded
// label, and counts under one fixed bucket since no policy row matched
// it): the frame drops as a nameless-or-named refusal, and a readable index enters the quarantine so the
// declaration's trailing deltas and stops swallow too. An index the gate
// cannot read cannot be quarantined and nothing could tell that
// declaration's trailing frames from another block's, so the stream ends
// instead of letting them surface as orphans. protocolViolation rules out
// a readable payload that names no tool_use block first
// (nativeReadsNoToolUseBlock).
func (g *nativeToolGateReader) dropUnreadableToolUse(payload []byte) bool {
	if !decodedNativeToolUse(payload) {
		return false
	}
	idx, readable := nativePayloadIndex(payload)
	name := nativeNameLabel(nativeUnreadableName(payload))
	g.log.Warn("native tool gate dropped an unreadable tool_use declaration",
		"org", g.orgID, "tool", name, "index", idx, "index_readable", readable)
	g.countDenied(nativeLabelUnreadable)
	if !readable {
		g.latchStreamEnd(nativeEndUnreadableIndex, "tool", name)
		return true
	}
	g.removeRun(idx)
	g.quarantine(idx)
	return true
}

// nativeReadsNoToolUseBlock reports whether a payload the typed block
// decode rejected still reads, member by member, as no tool_use
// declaration: its members decode, and the content_block type is a string
// other than "tool_use", or the block or its type is absent. Members are
// read the way the tagged decode reads them, under any casing: a block
// riding "Content_Block" or a type riding "TYPE" is still the block the
// gate would have decided on, so clearing it because no exact key exists
// would release a declaration raw. The scan counts any "tool_use"
// string — a finish whose stop_reason is tool_use declares there — so
// this is what tells such a frame from a block the gate cannot read: a
// type it cannot read as a string, or a payload whose members do not
// decode, stays a declaration (fail closed).
func nativeReadsNoToolUseBlock(payload []byte) bool {
	if _, ok := nativeMembers(payload); !ok {
		return false
	}
	members, _ := nativeObjectMembers(payload)
	for _, m := range members {
		if !strings.EqualFold(m.key, "content_block") {
			continue
		}
		if nativeBlockReadsToolUse(m.value) {
			return false
		}
	}
	return true // no block member, or every spelling of it names another type
}

// nativeBlockReadsToolUse reports whether one content_block value names a
// tool_use block, or cannot be read as naming another: a type spelled
// "tool_use" under any casing, a type the gate cannot read as a string,
// or a block that is not a decodable object. A block without a type
// member is no declaration.
func nativeBlockReadsToolUse(block []byte) bool {
	members, ok := nativeObjectMembers(block)
	if !ok {
		return true
	}
	for _, m := range members {
		if !strings.EqualFold(m.key, "type") {
			continue
		}
		var typ string
		if json.Unmarshal(m.value, &typ) != nil || typ == "tool_use" {
			return true
		}
	}
	return false
}

// unreadFrameEnds ends the stream for a payload the scan could not read
// through, and reports whether it did. The gate never saw what such a
// payload carries past its error, while a lenient client decoder — one
// that accepts a leading byte order mark, nesting past Go's depth limit
// or a NaN literal — may still decode a tool_use declaration from it:
// such a frame is ended, not forwarded. An empty payload is exempt:
// it scans as unread only because it holds no token, and a payload the
// scan read through hides nothing — the walk saw every value.
func (g *nativeToolGateReader) unreadFrameEnds(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	if _, unread := scanNativeToolUse(payload); !unread {
		return false
	}
	g.latchStreamEnd(nativeEndUnreadableIndex, "tool", "")
	return true
}

// nativeIndexValues lists the values of a payload's top-level index members
// under every casing, in wire order: the tagged decode, and a key-folding
// client behind it, address a block by a folded spelling exactly as by the
// exact one, so the gate must not be blind to it.
func nativeIndexValues(payload []byte) []json.RawMessage {
	members, ok := nativeObjectMembers(payload)
	if !ok {
		return nil
	}
	var values []json.RawMessage
	for _, m := range members {
		if strings.EqualFold(m.key, "index") {
			values = append(values, m.value)
		}
	}
	return values
}

// nativeNamesBlock reports whether a spelling of a payload's index member
// reads as a block index (nativeIntMember): some reading of the frame can
// then address a block by it.
func nativeNamesBlock(payload []byte) bool {
	for _, value := range nativeIndexValues(payload) {
		if _, readable := nativeIntMember(value); readable {
			return true
		}
	}
	return false
}

// nativeDecodedIndex reads a payload's index the way the block paths do:
// through the tagged decode, and only when the member is spelled once
// (nativeDecodes). ok is false for an index that names no block.
func nativeDecodedIndex(payload []byte) (int, bool) {
	var doc struct {
		Index *int `json:"index"`
	}
	if !nativeDecodes(payload, &doc, "index") || doc.Index == nil {
		return 0, false
	}
	return *doc.Index, true
}

// nativePayloadIndex reads a payload's top-level index member tolerantly
// (see nativeIntMember); ok=false when it is absent or not an integer.
func nativePayloadIndex(payload []byte) (int, bool) {
	members, ok := nativeMembers(payload)
	if !ok {
		return 0, false
	}
	return nativeIntMember(members["index"])
}

// nativeUnreadableName reads a tool_use declaration's name leniently:
// the frame was refused as unreadable or type-ambiguous, but a string
// name still identifies the refused tool for the log. It decides nothing
// and labels no counter series: the refusal counts under the unreadable
// bucket.
func nativeUnreadableName(payload []byte) string {
	var doc struct {
		ContentBlock struct {
			Name string `json:"name"`
		} `json:"content_block"`
	}
	if json.Unmarshal(payload, &doc) != nil {
		return ""
	}
	return doc.ContentBlock.Name
}

// quarantinedJunk reports whether an unparseable block-protocol frame
// must swallow silently. An index that survives the mangled payload
// swallows only when it belongs to a decided-deny run; an unrecoverable
// one swallows while any quarantine is live, because the window closes
// at the denied run's stop and forwarding mangled bytes then risks
// leaking fragments the decision already withheld.
func (g *nativeToolGateReader) quarantinedJunk(payload []byte) bool {
	if len(g.pendingDeny) == 0 {
		return false
	}
	if idx, ok := nativeQuarantineIndex(payload); ok && !g.pendingDeny[idx] {
		return false
	}
	return true
}

// nativeQuarantineIndex reads the index a quarantined-junk check may
// trust: the exact member, spelled once under any casing. An index with a
// second spelling is unreadable here: a key-folding client may read the
// other one, which can name a decided-deny run whose start never
// surfaced.
func nativeQuarantineIndex(payload []byte) (int, bool) {
	if nativeAmbiguous(payload, "index") {
		return 0, false
	}
	return nativePayloadIndex(payload)
}

// passthroughFrame forwards a frame the gate never acts on (pings,
// unknown event types): hold state stays untouched, so a keepalive
// cannot orphan a held run and a mid-run unknown event cannot bypass a
// decided denial. A payload the scan could not read through ends the
// stream as on the block-protocol path: an undecodable payload routes
// by its event line alone, so a hidden declaration must not ride a ping
// or unknown line through.
func (g *nativeToolGateReader) passthroughFrame(frame []byte, payload []byte) {
	if g.unreadFrameEnds(payload) {
		return
	}
	g.emitShifted(frame, payload)
}

// endProtocolFrame forwards a frame that ends the response for the relay
// (message_stop, error): an unresolved run resolves fail-closed. The deny
// quarantine stays in place — it is bounded, lives with the stream and is
// freed when the stream ends — so no frame of a decided-deny run can
// surface after this one. A payload the scan could not read through ends
// the stream instead of being forwarded (unreadFrameEnds): an
// undecodable payload is classified by its event line alone, so a hidden
// declaration must not ride a terminal line through.
func (g *nativeToolGateReader) endProtocolFrame(frame []byte, payload []byte) {
	g.discardHold(nativeDiscardTerminalInRun)
	if g.unreadFrameEnds(payload) {
		return
	}
	g.emitShifted(frame, payload)
}

// nativeBlockStart is the parsed content_block_start payload. Index is a
// pointer because a value int would alias an absent or null index to
// zero: nil names no block.
type nativeBlockStart struct {
	Index *int            `json:"index"`
	Block nativeBlockHead `json:"content_block"`
}

// blockStart decides a tool_use block at its declaration: a denial drops
// the run at once (its deltas and stop swallow later via the quarantine);
// an allowed run holds its frames until content_block_stop, where the
// args guard runs over the complete accumulation. A start frame whose
// input member already carries a complete document is guarded here. A
// start naming no block is a protocol violation: there is no index to
// hold, quarantine or renumber, and a tool_use among them ends the
// stream like a declaration whose index cannot be read.
func (g *nativeToolGateReader) blockStart(frame []byte, payload []byte) {
	var doc nativeBlockStart
	if !nativeDecodes(payload, &doc, "index", "content_block", "content_block.type", "content_block.name", "content_block.input") || doc.Index == nil {
		g.protocolViolation(frame, payload)
		return
	}
	if g.pendingDeny[*doc.Index] {
		return // a decided denial's re-declared index stays swallowed
	}
	if g.hold != nil {
		g.discardHold(nativeDiscardOverlapping) // overlapping runs violate the protocol: fail closed
	}
	if doc.Block.Type != "tool_use" {
		// A block of another type on a removed index stays removed with it.
		if !g.indexRemoved(*doc.Index) {
			g.emitShifted(frame, payload)
		}
		return
	}
	if doc.Block.Name == "" {
		g.denyRun(*doc.Index, nativeLabelUnreadable) // nameless executable declaration: fail closed, counted where no row could match
		return
	}
	if d := g.engine.Decide(g.ctx, g.orgID, g.subject, doc.Block.Name); d.Action == toolpolicy.ActionDeny {
		g.denyRun(*doc.Index, nativeDecidedLabel(d.Matched))
		return
	}
	if g.startInputDenied(&doc.Block) {
		g.denyRun(*doc.Index, nativeLabelArgsGuard)
		return
	}
	g.hold = &nativeToolRun{rawIdx: *doc.Index, name: doc.Block.Name, frames: [][]byte{frame}, framesLen: len(frame), startInput: doc.Block.Input}
}

// startInputDenied runs the declared-args guard over a start frame's
// complete input member. A non-empty input that is not the empty
// placeholder is a complete argument document the model may rely on —
// guarding it closes the gap where a denial-hiding payload rides the
// start frame and no deltas ever arrive. An absent input and the empty
// placeholder defer to the stop-time accumulation.
func (g *nativeToolGateReader) startInputDenied(block *nativeBlockHead) bool {
	if len(block.Input) == 0 || nativeEmptyObject(block.Input) {
		return false
	}
	rep := g.engine.GuardDeclaredArgs(g.ctx, g.orgID, g.subject, block.Name, block.Input)
	return rep.Denied
}

// nativeEmptyObject reports whether a declared input is the wire's empty
// argument placeholder: a JSON object without members, however its
// interior whitespace is spelled (`{}`, `{ }`). Such an input carries no
// argument a schema could require, so it is never a complete document.
func nativeEmptyObject(raw []byte) bool {
	members, ok := nativeObjectMembers(raw)
	return ok && len(members) == 0
}

// nativeBlockDelta is the parsed content_block_delta payload. Index is a
// pointer because a value int would alias an absent or null index to
// zero: nil names no block.
type nativeBlockDelta struct {
	Index *int `json:"index"`
	Delta struct {
		Type        string `json:"type"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
}

// blockDelta accumulates one input_json_delta of the held run, swallows
// the deltas of a quarantined deny run, and forwards deltas of ordinary
// blocks with the visible index. Anything else arriving mid-run
// violates the protocol and resolves the run fail-closed — a frame
// aimed at the discarded run's own index swallows with it (its start
// was never visible), while another block's frame still forwards. A
// delta that would cross the bounded-hold caps discards the run
// fail-closed instead of growing the hold without limit. A delta naming
// no block is such a violation: it accumulates into nothing.
func (g *nativeToolGateReader) blockDelta(frame []byte, payload []byte) {
	var doc nativeBlockDelta
	if !nativeDecodes(payload, &doc, "index", "delta", "delta.type", "delta.partial_json") || doc.Index == nil {
		g.protocolViolation(frame, payload)
		return
	}
	if g.pendingDeny[*doc.Index] {
		return // swallowed whole with its decided-deny run
	}
	if g.hold == nil || *doc.Index != g.hold.rawIdx {
		// Another block's delta: its start was visible, quarantined, or not
		// yet declared. A run held while it arrives is an overlapping run
		// and discards fail-closed; a removed index stays swallowed.
		g.discardHold(nativeDiscardOverlapping)
		if !g.indexRemoved(*doc.Index) {
			g.emitShifted(frame, payload)
		}
		return
	}
	if doc.Delta.Type != "input_json_delta" {
		// The violating frame belongs to the run now discarded: its start
		// was never visible, so it swallows with the run — a mismatched
		// delta must not surface headless under another block's index.
		g.discardHold(nativeDiscardDeltaType)
		return
	}
	if ok, trip := g.holdAccepts(len(doc.Delta.PartialJSON), len(frame)); !ok {
		g.discardHold(trip)
		return
	}
	g.hold.args.WriteString(doc.Delta.PartialJSON)
	g.hold.frames = append(g.hold.frames, frame)
	g.hold.framesLen += len(frame)
}

// holdAccepts reports whether the held run may absorb one more frame
// under the bounded-hold caps; otherwise it names the first cap the
// frame would cross (args bytes, frame count, then total frame bytes).
func (g *nativeToolGateReader) holdAccepts(argsNext, frameNext int) (bool, nativeDiscardReason) {
	run := g.hold
	switch {
	case run.args.Len()+argsNext > nativeHoldMaxArgsBytes:
		return false, nativeDiscardArgsBytes
	case len(run.frames)+1 > g.holdMaxFrames:
		return false, nativeDiscardFrameCount
	case run.framesLen+frameNext > nativeHoldMaxFramesBytes:
		return false, nativeDiscardFrameBytes
	}
	return true, ""
}

// blockStop resolves the held run at its content_block_stop: the args
// guard runs over the COMPLETE accumulation, a denial drops the run
// (before the client ever saw a fragment), an allow releases the buffered
// frames with their visible indices. A quarantined index's stop closes
// its quarantine entry; the removal ledger keeps that index's later frames
// swallowed. A stop naming no block is a protocol violation: it may
// not resolve a hold or close a quarantine at zero.
func (g *nativeToolGateReader) blockStop(frame []byte, payload []byte) {
	var doc struct {
		Index *int `json:"index"`
	}
	if !nativeDecodes(payload, &doc, "index") || doc.Index == nil {
		g.protocolViolation(frame, payload)
		return
	}
	if g.pendingDeny[*doc.Index] {
		delete(g.pendingDeny, *doc.Index) // the denied run is fully consumed
		return
	}
	if g.hold != nil && *doc.Index == g.hold.rawIdx {
		if ok, trip := g.holdAccepts(0, len(frame)); !ok {
			g.discardHold(trip) // the stop is one of the run's buffered frames: the caps bind on it too
			return
		}
		g.hold.frames = append(g.hold.frames, frame) // the stop belongs to the release set
		g.hold.framesLen += len(frame)
		g.resolveHold()
		return
	}
	if g.hold != nil {
		g.discardHold(nativeDiscardOverlapping) // a stop for another block leaves the open run unresolved: fail closed
	}
	if g.indexRemoved(*doc.Index) {
		return // the removal ledger keeps a removed index swallowed once its quarantine entry closed
	}
	g.emitShifted(frame, payload)
}

// resolveHold settles the open allowed run at its content_block_stop:
// the guard input is the delta accumulation when one arrived, else the
// start frame's declared input, else the empty document.
func (g *nativeToolGateReader) resolveHold() {
	run := g.hold
	g.hold = nil
	args := run.args.Bytes()
	if len(args) == 0 {
		args = run.startInput
	}
	if len(args) == 0 {
		args = emptyNativeInput
	}
	if rep := g.engine.GuardDeclaredArgs(g.ctx, g.orgID, g.subject, run.name, args); rep.Denied {
		g.denyRun(run.rawIdx, nativeLabelArgsGuard)
		return
	}
	g.keptCnt++
	g.releaseRun(run)
}

// releaseRun forwards a held run's buffered frames through the normal
// shifted path: a release after earlier removals renumbers indices
// exactly like a resolved keep, so neither a resolved keep nor a D-15
// fail-open release ever exposes a raw wire index the client cannot
// reconcile with the visible sequence.
func (g *nativeToolGateReader) releaseRun(run *nativeToolRun) {
	for _, frame := range run.frames {
		ev, _ := parseNativeSSEFrame(frame)
		g.emitShifted(frame, []byte(ev.Data))
	}
}

// messageDelta rewrites a stranded stop_reason: a "tool_use" finish whose
// every declared call was removed (denied or discarded) would strand the
// consumer's tool loop, so it normalizes to "end_turn" (the JSON surface
// pins the same contract). A survivor anywhere in the stream keeps the
// loop alive. A finish frame whose payload the scan could not read
// through ends the stream instead of being forwarded (unreadFrameEnds);
// one the scan read through still forwards unchanged.
func (g *nativeToolGateReader) messageDelta(frame []byte, payload []byte) {
	var doc struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if !nativeDecodes(payload, &doc, "delta", "delta.stop_reason") {
		if g.unreadFrameEnds(payload) {
			return
		}
		g.forward(frame)
		return
	}
	if g.hold != nil {
		g.discardHold(nativeDiscardFinishInRun) // a finish inside an unresolved run violates the protocol
	}
	if doc.Delta.StopReason == "tool_use" && g.removedCnt > 0 && g.keptCnt == 0 {
		if out, ok := rewriteNativeStopReason(frame, payload); ok {
			g.forward(out)
			return
		}
	}
	g.forward(frame)
}

// denyRun drops a tool_use block at wire index rawIdx: the index enters
// the deny quarantine (its trailing deltas and stops swallow), the removal
// counts immediately (blocks after it shift down), and a refusal counts
// under label, which is always a configured pattern or a fixed bucket —
// never the wire name. An empty label (a discarded hold) counts nothing
// (chat parity). The quarantine is consulted first: an upstream
// that never stops the runs it denies fills both structures in step and
// reports the live quarantine.
func (g *nativeToolGateReader) denyRun(rawIdx int, label string) {
	g.countDenied(label)
	g.quarantine(rawIdx)
	g.removeRun(rawIdx)
}

// removeRun records one removed tool_use block: it shifts the indices of
// later frames and counts toward the stranded-finish rewrite. A wire
// index counts once — a frame that breaks a held run and declares a
// tool_use at that same run's index refuses through both paths, and a
// second removal would shift every later frame twice. The index then
// stays removed for the rest of the stream: a valid stream never reuses
// one, so its later deltas and stops are the removed run's own frames.
func (g *nativeToolGateReader) removeRun(rawIdx int) {
	if g.indexRemoved(rawIdx) {
		return
	}
	g.removedCnt++
	g.noteRemovedIndex(rawIdx)
}

// indexRemoved reports whether rawIdx is already in the removal ledger.
func (g *nativeToolGateReader) indexRemoved(rawIdx int) bool {
	at := sort.SearchInts(g.removedIdx, rawIdx)
	return at < len(g.removedIdx) && g.removedIdx[at] == rawIdx
}

// countDenied counts a refusal under its counter label, which only
// nativeDecidedLabel or the fixed buckets supply; an empty label (a
// discarded hold) counts nothing (chat parity).
func (g *nativeToolGateReader) countDenied(label string) {
	if label == "" {
		return
	}
	metrics.ToolPolicyDeniedTotal.WithLabelValues(g.orgID, label).Inc()
}

// noteRemovedIndex keeps the removed wire indices ascending (a
// host-ordered upstream may remove out of order): the visible index of a
// later frame counts the removals below it by binary search. The ledger
// holds at most quarantineMax indices: past it a removal goes unrecorded,
// so the frames it should have shifted cannot be renumbered and the
// stream ends instead.
func (g *nativeToolGateReader) noteRemovedIndex(rawIdx int) {
	if len(g.removedIdx) >= g.quarantineMax {
		g.latchStreamEnd(nativeEndRemovedIndexCap, "removed", len(g.removedIdx), "cap", g.quarantineMax)
		return
	}
	at := sort.SearchInts(g.removedIdx, rawIdx)
	g.removedIdx = append(g.removedIdx, 0)
	copy(g.removedIdx[at+1:], g.removedIdx[at:])
	g.removedIdx[at] = rawIdx
}

// quarantine enters a decided-deny run's wire index, bounded: once
// quarantineMax live indices are held, a new one cannot be tracked, so
// its trailing frames could not be swallowed — the gate latches a
// fail-closed stream end instead of forwarding them.
func (g *nativeToolGateReader) quarantine(rawIdx int) {
	if g.pendingDeny == nil {
		g.pendingDeny = make(map[int]bool)
	}
	if g.pendingDeny[rawIdx] {
		return
	}
	if len(g.pendingDeny) >= g.quarantineMax {
		g.latchStreamEnd(nativeEndQuarantineFull, "quarantined", len(g.pendingDeny), "cap", g.quarantineMax)
		return
	}
	g.pendingDeny[rawIdx] = true
}

// nativeStreamEndPlace is the silent-failure place of a gate-initiated
// stream end; its reasons are registered in pkg/metrics.
const nativeStreamEndPlace = "native_toolgate_stream_end"

// Stream-end reasons: what the gate ran out of. The values are the
// silent-failure reason labels, so one stream end reads the same in its
// Warn line and on /metrics.
const (
	nativeEndQuarantineFull  = "deny_quarantine_full"
	nativeEndRemovedIndexCap = "removed_index_cap"
	// A declaration whose index the gate cannot read, and a payload it
	// cannot read through at all (unreadFrameEnds): alike unreadable.
	nativeEndUnreadableIndex = "unreadable_tool_use_index"
)

// latchStreamEnd latches the fail-closed stream end and reports it once
// per stream.
func (g *nativeToolGateReader) latchStreamEnd(reason string, attrs ...any) {
	if g.stopErr != nil {
		return
	}
	g.stopErr = errNativeUntrackable
	g.log.Warn("native tool gate ended the stream fail-closed", append([]any{"org", g.orgID, "reason", reason}, attrs...)...)
	metrics.SilentFailure(nativeStreamEndPlace, reason)
}

// nativeDiscardReason names why an open allowed run was discarded
// fail-closed. The value doubles as the silent-failure reason label, so
// one discard reads the same in its Warn line and on /metrics.
type nativeDiscardReason string

// nativeDiscardPlace is the silent-failure map place of a discarded hold
// (the pairs are registered in pkg/metrics silentFailurePlaces).
const nativeDiscardPlace = "native_toolgate_hold"

// Discard reasons: the three bounded-hold caps first, then the upstream
// protocol violations that resolve an open run.
const (
	nativeDiscardArgsBytes     nativeDiscardReason = "cap_args_bytes"
	nativeDiscardFrameCount    nativeDiscardReason = "cap_frame_count"
	nativeDiscardFrameBytes    nativeDiscardReason = "cap_frame_bytes"
	nativeDiscardMalformed     nativeDiscardReason = "malformed_frame"
	nativeDiscardOverlapping   nativeDiscardReason = "overlapping_run"
	nativeDiscardDeltaType     nativeDiscardReason = "delta_type_mismatch"
	nativeDiscardFinishInRun   nativeDiscardReason = "finish_inside_run"
	nativeDiscardTerminalInRun nativeDiscardReason = "terminal_inside_run"
)

// discardHold drops the unresolved allowed run fail-closed: its buffered
// frames were never guardable and release nothing. denyRun marks the
// removal and quarantines the index, so the run's trailing frames
// swallow. The discard is never silent — a dropped call is a tool
// invocation the client never sees — so it warns with the request logger
// and counts under the silent-failure map by reason.
func (g *nativeToolGateReader) discardHold(reason nativeDiscardReason) {
	run := g.hold
	if run == nil {
		return
	}
	g.hold = nil
	g.denyRun(run.rawIdx, "")
	g.log.Warn("native tool gate discarded a held tool_use",
		"org", g.orgID, "tool", nativeNameLabel(run.name), "reason", reason,
		"frames", len(run.frames), "frame_bytes", run.framesLen, "args_bytes", run.args.Len())
	metrics.SilentFailure(nativeDiscardPlace, string(reason))
}

// nativeNameLabelBound caps how many bytes of an upstream-declared tool
// name reach a log attribute. A name is wire bytes nothing bounds (a
// line may be 8 MiB), so a discarded run's Warn reports it cut.
const nativeNameLabelBound = 64

// nativeNameLabelCut marks a name nativeNameLabel cut, keeping it
// distinct from a real name of the kept length.
const nativeNameLabelCut = "..."

// nativeNameLabel bounds a wire-declared tool name for a log attribute:
// at most nativeNameLabelBound bytes of the name (never splitting a rune)
// followed by nativeNameLabelCut when it was cut. Only logs take it: the
// per-tool counter keeps a child per distinct label forever, so it takes
// a configured pattern or a fixed bucket instead.
func nativeNameLabel(name string) string {
	if len(name) <= nativeNameLabelBound {
		return name
	}
	cut := nativeNameLabelBound
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + nativeNameLabelCut
}

// Per-tool counter labels of a native refusal that no deny row's pattern
// labels. The counter keeps a child per distinct label for the life of
// the process and a tool name is wire bytes, so a name no configured row
// bounds never becomes a label.
const (
	// nativeLabelUnreadable: a declaration the gate could not read, or
	// that names no tool, so no row could match its name.
	nativeLabelUnreadable = "unreadable_tool_use"
	// nativeLabelArgsGuard: the declared-args guard refused; its verdict
	// names no policy row.
	nativeLabelArgsGuard = "declared_args_guard"
)

// nativeDecidedLabel is the counter label of a decided denial: the
// pattern of the row that denied the call, which the org's configured
// rows bound (an exact pattern is the tool's own name). A decision that
// names no pattern falls to the unreadable bucket rather than the wire.
func nativeDecidedLabel(matched string) string {
	if matched == "" {
		return nativeLabelUnreadable
	}
	return matched
}

// emitShifted forwards a frame, renumbering its content_block index past
// earlier removals. Unmodified frames pass byte-identically.
func (g *nativeToolGateReader) emitShifted(frame []byte, payload []byte) {
	if len(g.removedIdx) > 0 {
		if out, ok := rewriteNativeIndex(frame, payload, g.removedIdx); ok {
			g.forward(out)
			return
		}
	}
	g.forward(frame)
}

func (g *nativeToolGateReader) forward(frame []byte) { g.out = append(g.out, frame...) }

// parseNativeSSEFrame splits one complete frame into the apiformat.SSEEvent
// view the relay's parser produces: the event field and the data lines
// joined with LF, each line read through the relay's own field rule
// (apiformat.SSEField) — a bare `event` line clears the explicit name
// and a bare `data` line is an empty data line. Record splitting and
// content stripping share the package's terminator rules, so LF, CRLF
// and lone-CR frames decode identically, and an event name the relay
// would not match ("message_stop " with a trailing space) does not match
// here either: the relay keeps draining that stream, so the gate must
// not treat the frame as its end. The joined payload grows by amortized
// append: a frame may carry the whole frame bound in tiny data lines,
// and a per-line string concatenation would copy the accumulated payload
// again for each.
func parseNativeSSEFrame(frame []byte) (apiformat.SSEEvent, bool) {
	var ev apiformat.SSEEvent
	var data []byte
	hasData := false
	for _, line := range apiformat.SSERecordLines(frame) {
		name, value := apiformat.SSEField(apiformat.SSELineContent(line))
		switch string(name) {
		case "event":
			ev.Event = string(value)
		case "data":
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, value...)
			hasData = true
		}
	}
	ev.Data = string(data)
	return ev, hasData
}

// nativeMembers decodes a payload into its top-level members, keeping
// every member's raw bytes: a surgical re-encode that preserves number
// precision (a map[string]any round-trip would corrupt large int64s into
// floats) and unknown members verbatim.
func nativeMembers(payload []byte) (map[string]json.RawMessage, bool) {
	members := map[string]json.RawMessage{}
	if json.Unmarshal(payload, &members) != nil {
		return nil, false
	}
	return members, true
}

// nativeMember is one object member: its key and raw value, in wire order.
type nativeMember struct {
	key   string
	value json.RawMessage
}

// nativeObjectMembers lists an object's direct members in wire order; ok
// is false for bytes that do not decode as one JSON object. Unlike a map
// decode it keeps repeated keys apart.
func nativeObjectMembers(raw []byte) ([]nativeMember, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	var members []nativeMember
	for dec.More() {
		tok, err := dec.Token() // the member key
		if err != nil {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		members = append(members, nativeMember{key: tok.(string), value: value})
	}
	return members, true
}

// nativeAmbiguous reports whether a decision-bearing member is spelled
// more than once in an object payload. Go's tagged decode accepts a
// case-folded key and lets the LAST match win, so a later alias can name
// the member the gate decides on while an exact-key or first-wins client
// reads another. Each path names such a member, dotted into nested
// objects; a member spelled twice under any casing is ambiguous whatever
// the values say, and unknown members stay untouched.
func nativeAmbiguous(payload []byte, paths ...string) bool {
	for _, path := range paths {
		if nativePathRepeats(payload, strings.Split(path, ".")) {
			return true
		}
	}
	return false
}

// nativePathRepeats follows one dotted member path into raw and reports
// whether its first member repeats; see nativeAmbiguous.
func nativePathRepeats(raw []byte, path []string) bool {
	members, ok := nativeObjectMembers(raw)
	if !ok {
		return false
	}
	var matched []json.RawMessage
	for _, m := range members {
		if strings.EqualFold(m.key, path[0]) {
			matched = append(matched, m.value)
		}
	}
	switch {
	case len(matched) > 1:
		return true
	case len(matched) == 1 && len(path) > 1:
		return nativePathRepeats(matched[0], path[1:])
	}
	return false
}

// nativeDecodes reports whether a frame payload decodes into doc with
// every one of its decision-bearing members (paths, dotted) spelled
// once: an aliased member is read as a payload the gate cannot decode,
// never gated under one reading and released under another.
func nativeDecodes(payload []byte, doc any, paths ...string) bool {
	if json.Unmarshal(payload, doc) != nil {
		return false
	}
	return !nativeAmbiguous(payload, paths...)
}

// nativeTypeAmbiguous reports whether a payload spells its type member
// more than once with differing values, one of them a block-protocol
// event: a client may take any spelling, so the frame is handled as a
// protocol violation instead of under the one the tagged decode picks.
// Spellings that agree name one event and are not ambiguous.
func nativeTypeAmbiguous(payload []byte) bool {
	members, ok := nativeObjectMembers(payload)
	if !ok {
		return false
	}
	var spellings []string
	for _, m := range members {
		if !strings.EqualFold(m.key, "type") {
			continue
		}
		var typ string
		if json.Unmarshal(m.value, &typ) == nil {
			spellings = append(spellings, typ)
		}
	}
	if len(spellings) < 2 {
		return false
	}
	differ, routed := false, nativePayloadRoutedEvents[spellings[0]]
	for _, typ := range spellings[1:] {
		differ = differ || typ != spellings[0]
		routed = routed || nativePayloadRoutedEvents[typ]
	}
	return differ && routed
}

// nativeIntMember reads an integer member tolerantly: exact int64 first,
// then an integral float64 that converts back exactly inside the
// platform int range (JSON numbers unmarshal as float64 under a plain
// map decode; the raw form keeps the choice available). A number the
// conversion cannot represent is not an index: a lossy conversion would
// quarantine or renumber a block the wire never named.
func nativeIntMember(raw json.RawMessage) (int, bool) {
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	if v, err := n.Int64(); err == nil {
		return nativeExactInt(v)
	}
	f, err := n.Float64()
	if err != nil || f != math.Trunc(f) || f < -1<<63 || f >= 1<<63 {
		return 0, false
	}
	return nativeExactInt(int64(f))
}

// nativeExactInt reports v as the platform int and whether that int converts
// back to v exactly; see nativeIntMember. A value that does not round-trip is
// not an index: callers read the int only when the flag is true.
func nativeExactInt(v int64) (int, bool) {
	i := int(v)
	return i, int64(i) == v
}

// rewriteNativeIndex renumbers a frame's top-level index member for the
// shifted visible stream, splicing the re-encoded members into the
// original frame's data line (the rewrite is semantic: member ORDER may
// normalize, but member VALUES stay raw — numbers never lose precision).
// Frames without an index, or with none above a removal, pass unchanged:
// the visible index is the raw index minus the removals BELOW it.
func rewriteNativeIndex(frame []byte, payload []byte, removed []int) ([]byte, bool) {
	members, ok := nativeMembers(payload)
	if !ok {
		return frame, false
	}
	idx, ok := nativeIntMember(members["index"])
	if !ok {
		return frame, false
	}
	shift := sort.SearchInts(removed, idx)
	if shift == 0 {
		return frame, false
	}
	members["index"] = json.RawMessage(strconv.Itoa(idx - shift))
	return spliceNativeDataLine(frame, members)
}

// rewriteNativeStopReason rewrites a message_delta's stop_reason member to
// end_turn, splicing the re-encoded members into the original frame so
// the rest of the message stays raw (usage rides message_delta).
func rewriteNativeStopReason(frame []byte, payload []byte) ([]byte, bool) {
	members, ok := nativeMembers(payload)
	if !ok {
		return frame, false
	}
	var delta map[string]json.RawMessage
	if json.Unmarshal(members["delta"], &delta) != nil {
		return frame, false
	}
	if _, ok := delta["stop_reason"]; !ok {
		return frame, false
	}
	delta["stop_reason"] = json.RawMessage(`"end_turn"`)
	rewritten, err := nativeJSONMarshal(delta)
	if err != nil {
		return frame, false
	}
	members["delta"] = rewritten
	return spliceNativeDataLine(frame, members)
}

// nativeDataLine reports whether an SSE record line is a data field by
// the parser's rule (apiformat.SSEField): its name is "data", so a bare
// "data" line is one.
func nativeDataLine(content []byte) bool {
	name, _ := apiformat.SSEField(content)
	return string(name) == "data"
}

// spliceNativeDataLine replaces a frame's data-line run with a single
// data line carrying the re-encoded members — every data field folds
// into it, a bare `data` line included — preserving every other record
// line byte-verbatim: event/id/retry/comment lines, their terminators,
// CR-vs-LF style. A frame without a data line passes unchanged.
func spliceNativeDataLine(frame []byte, members map[string]json.RawMessage) ([]byte, bool) {
	enc, err := json.Marshal(members)
	if err != nil {
		return frame, false
	}
	var out []byte
	spliced := false
	for _, line := range apiformat.SSERecordLines(frame) {
		content := apiformat.SSELineContent(line)
		if !nativeDataLine(content) {
			out = append(out, line...)
			continue
		}
		if spliced {
			continue // later data lines fold into the single spliced one
		}
		out = append(out, "data: "...)
		out = append(out, enc...)
		out = append(out, line[len(content):]...) // the line's own terminator
		spliced = true
	}
	if !spliced {
		return frame, false
	}
	return out, true
}

// scanNativeToolUse walks a JSON payload through to its end for a decoded
// "tool_use" string value (the native protocol names blocks through
// content_block.type). unread reports a walk that stopped on a decode
// error before it reached the payload's end: the payload may then carry a
// declaration the walk never saw. Numbers stay exact for that reason —
// converting them to float64 fails beyond its range and would end the
// walk early, while clients still decode such a payload.
func scanNativeToolUse(payload []byte) (toolUse, unread bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return false, true
	}
	if open, ok := tok.(json.Delim); ok && (open == '{' || open == '[') {
		if toolUse, unread = scanToolUseValues(dec); unread {
			return toolUse, true
		}
	}
	_, err = dec.Token() // only a clean end may follow a value the walk read through: any byte or error past it is unread
	return toolUse, !errors.Is(err, io.EOF)
}

// declaresNativeToolUse reports whether the activation scan must treat a
// payload as carrying the "tool_use" block type: it decoded one, or the
// walk could not read the payload through. Over-detection is harmless —
// activation only turns filtering on — while a miss streams a denied
// declaration un-gated.
func declaresNativeToolUse(payload []byte) bool {
	toolUse, unread := scanNativeToolUse(payload)
	return toolUse || unread
}

// decodedNativeToolUse reports whether the scan decoded a "tool_use"
// string value. Unlike declaresNativeToolUse it does not count an unread
// payload: the refusal of an undecodable frame keys on a declaration the
// gate actually read, so a frame that merely broke a held run keeps
// swallowing with it instead of ending the stream.
func decodedNativeToolUse(payload []byte) bool {
	toolUse, _ := scanNativeToolUse(payload)
	return toolUse
}

// scanToolUseValues walks every value of an open container through its
// closing delimiter, and remembers a declaration seen on the way: the
// walk does not stop at one, since bytes past it are still unread bytes.
// See scanNativeToolUse.
func scanToolUseValues(dec *json.Decoder) (toolUse, unread bool) {
	for dec.More() {
		found, bad := scanToolUseValue(dec)
		toolUse = toolUse || found
		if bad {
			return toolUse, true
		}
	}
	_, err := dec.Token() // consume the container's closing delimiter
	return toolUse, err != nil
}

// scanToolUseValue reads one value of an open container: a "tool_use"
// string is the declaration, a nested container recurses.
func scanToolUseValue(dec *json.Decoder) (toolUse, unread bool) {
	tok, err := dec.Token()
	if err != nil {
		return false, true
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		value, _ := tok.(string)
		return value == "tool_use", false
	}
	if delim != '{' && delim != '[' {
		return false, false
	}
	return scanToolUseValues(dec)
}
