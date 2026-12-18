package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/metrics"
)

func (gw *gateway) guardHook() *guardhooks.Hook {
	if gw.guardWatch != nil {
		if h := gw.guardWatch.currentHook(); h != nil {
			return h
		}
	}
	if gw.guardLifecycle != nil {
		return gw.guardLifecycle.ActiveHook()
	}
	return gw.guardHooks
}

// A request keeps its selected evaluator across admission, policy, retries
// and stream delivery. A bound nil hook also represents a decision.
func (gw *gateway) guardContext(ctx context.Context) context.Context {
	if _, bound := guardhooks.RequestHook(ctx); bound {
		return ctx
	}
	return guardhooks.WithRequestHook(ctx, gw.guardHook())
}

func (gw *gateway) bindRequestGuard(r *http.Request) context.Context {
	if _, bound := guardhooks.RequestHook(r.Context()); !bound {
		*r = *r.WithContext(guardhooks.WithRequestHook(r.Context(), gw.guardHook()))
	}
	return r.Context()
}

// guardApply and guardFailureOutcome are the two decisions of the enforce
// paths below, behind package variables. guardhooks.Hook.Apply answers an
// error only as ErrDenied (a failed detector denies, audits, or is swallowed
// by its mode), and the callers reach FailureOutcome only outside the shadow
// posture, where it always blocks: neither the foreign-error exits nor the
// non-blocking exit can run through a real hook. Tests substitute a foreign
// error and a non-blocking verdict to prove those exits.
var (
	guardApply          = (*guardhooks.Hook).Apply
	guardFailureOutcome = guardhooks.FailureOutcome
)

// auditShadowGuard is the shadow posture shared by both guard paths: the
// payload is forwarded unchanged and every verdict, detection or failure,
// is audited.
func (gw *gateway) auditShadowGuard(stage string, h *guardhooks.Hook, text string) {
	_, hits, applyErr := h.Apply(text)
	detectorFailure := hasDetectorFailure(hits)
	if len(hits) > 0 && !detectorFailure && (applyErr == nil || errors.Is(applyErr, guardhooks.ErrDenied)) {
		gw.guardDetectionAudit(stage, hits)
	}
	// Every detector failure must audit even when the hook's mode converts
	// the failure into a non-error result (log mode returns err == nil with
	// a detector-failure hit), otherwise a shadow + log-mode hook would
	// evaluate and stay silent.
	if detectorFailure || (applyErr != nil && !errors.Is(applyErr, guardhooks.ErrDenied)) {
		gw.guardFailureAudit(stage, guardhooks.VerdictAuditOnly)
	}
}

func (gw *gateway) applyRequestGuards(ctx context.Context, body []byte) ([]byte, error) {
	if h, bound := guardhooks.RequestHook(ctx); bound {
		return gw.applyGuardHook(h, body)
	}
	return gw.applyEgressGuards(body)
}

func (gw *gateway) applyEgressGuards(body []byte) ([]byte, error) {
	return gw.applyGuardHook(gw.guardHook(), body)
}

func (gw *gateway) applyGuardHook(h *guardhooks.Hook, body []byte) ([]byte, error) {
	if h == nil || !h.Enabled() {
		return body, nil
	}
	text := string(body)
	// The policy runtime is the authority on shadow vs enforce. In shadow the
	// gateway downgrades every guard verdict — detection or failure — to an
	// audit-only event and forwards the body unchanged; the hook's own mode
	// stays a construction detail, never a second source of truth.
	if gw.guardPolicyIsShadow() {
		gw.auditShadowGuard("egress", h, text)
		return body, nil
	}
	mutated, hits, applyErr := guardApply(h, text)
	if applyErr != nil && !errors.Is(applyErr, guardhooks.ErrDenied) {
		verdict, blocked := guardFailureOutcome(gw.guardFailureMode(), applyErr)
		gw.guardFailureAudit("egress", verdict)
		if !blocked {
			return body, nil
		}
		return nil, applyErr
	}
	if len(hits) == 0 {
		return body, nil
	}
	gw.accountGuardDetection("guard hook detection", h, hits)
	if applyErr != nil {
		return nil, applyErr
	}
	if mutated != nil {
		return mutated, nil
	}
	return body, nil
}

// accountGuardDetection counts every hit of one guard detection in the
// shared GuardHooksTotal counter and logs the detection under message.
func (gw *gateway) accountGuardDetection(message string, h *guardhooks.Hook, hits []guardhooks.Hit) {
	for _, hit := range hits {
		metrics.GuardHooksTotal.WithLabelValues(
			string(h.Mode()),
			string(hit.Category),
			string(hit.Outcome),
		).Inc()
	}
	gw.log.Info(message,
		"mode", string(h.Mode()),
		"categories", categoryList(hits),
	)
}

// categoryList renders hits as "cat(outcome), ..." for the log line.
func categoryList(hits []guardhooks.Hit) string {
	out := make([]string, 0, len(hits))
	for _, hit := range hits {
		out = append(out, string(hit.Category)+":"+string(hit.Outcome))
	}
	return joinStrings(out, ", ")
}

// joinStrings is a tiny local join to avoid importing strings for one line.
func joinStrings(parts []string, sep string) string {
	if len(parts) == 0 {
		return ""
	}
	var b bytes.Buffer
	for i, p := range parts {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(p)
	}
	return b.String()
}

// mcpParamGuard is the MCP-06 pre-egress guard for tool-call params. It
// adapts the gateway's guard hooks (the same mode/metrics/logging used on the
// chat path) to the mcpagg.Hook interface the proxy calls before forwarding.
//
// It resolves the hook per Scan via gw.guardHook — the same live resolution
// as the chat egress path — so runtime pack activations apply to MCP tool
// params too, regardless of the init order in buildGateway. When the hooks
// are disabled (mode off / nil) it passes params through untouched (mode
// "off") — the proxy then sends them as-is.
type mcpParamGuard struct {
	gw *gateway
}

// Scan implements mcpagg.Hook. params is the raw tool arguments (JSON). It
// returns the (possibly redacted) params to forward, a non-empty denyReason
// when the active mode is deny and a category was detected (the proxy drops the
// call with a 409 denied), and the mode that applied.
func (g *mcpParamGuard) Scan(_ context.Context, params []byte) ([]byte, string, string) {
	h := g.gw.guardHook()
	if h == nil || !h.Enabled() {
		// off / unset: pass through untouched.
		return params, "", string(guardhooks.ModeOff)
	}
	text := string(params)
	if g.gw.guardPolicyIsShadow() {
		g.gw.auditShadowGuard("mcp_tool_params", h, text)
		return params, "", string(guardhooks.ModeLog)
	}
	mutated, hits, applyErr := guardApply(h, text)
	mode := string(h.Mode())
	if applyErr != nil && !errors.Is(applyErr, guardhooks.ErrDenied) {
		verdict, blocked := guardFailureOutcome(g.gw.guardFailureMode(), applyErr)
		g.gw.guardFailureAudit("mcp_tool_params", verdict)
		if blocked {
			return params, "mcp tool params guard evaluation failed", mode
		}
		return params, "", mode
	}
	if len(hits) == 0 {
		return params, "", mode
	}
	// Same detection metric as the chat path (shared counter, mode/category/
	// outcome) — operators see MCP param detections alongside chat ones.
	g.gw.accountGuardDetection("mcp guard hook detection", h, hits)
	if errors.Is(applyErr, guardhooks.ErrDenied) {
		return params, "mcp tool params denied by guard hooks (" + string(h.Mode()) + ")", mode
	}
	// Any other evaluation error already returned above the detection loop.
	if mutated != nil {
		return mutated, "", mode
	}
	return params, "", mode
}

func hasDetectorFailure(hits []guardhooks.Hit) bool {
	for _, hit := range hits {
		if hit.Category == guardhooks.CatDetectorFailure {
			return true
		}
	}
	return false
}

// guardFailureMode shares the gateway's existing shadow/enforce policy mode
// with guardhook detector failures. Unwired/unknown policy state fails closed.
// guardPolicyIsShadow reports whether the active policy runtime pins the
// shadow (audit-only) posture for guard evaluation.
func (gw *gateway) guardPolicyIsShadow() bool {
	return gw.policyRuntime != nil && gw.policyRuntime.mode == PolicyModeShadow
}

func (gw *gateway) guardFailureMode() guardhooks.FailureMode {
	if gw.policyRuntime != nil && gw.policyRuntime.mode == PolicyModeShadow {
		return guardhooks.FailureModeShadow
	}
	return guardhooks.FailureModeEnforce
}

// guardFailureAudit records only the operation and failure class, never the
// inspected content. Shadow failures are auditable but do not block traffic.
func (gw *gateway) guardFailureAudit(operation string, verdict guardhooks.Verdict) {
	l := slog.Default()
	if gw != nil && gw.log != nil {
		l = gw.log
	}
	l.Warn("guard evaluation failed", "operation", operation, "verdict", string(verdict), "failure_class", "detector_error")
}

func (gw *gateway) guardDetectionAudit(operation string, hits []guardhooks.Hit) {
	l := slog.Default()
	if gw != nil && gw.log != nil {
		l = gw.log
	}
	l.Info("guard detection (shadow)", "operation", operation, "categories", categoryList(hits))
}
