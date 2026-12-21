package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	apierrors "github.com/reireirei/yabanin/pkg/errors"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// packServiceCoverage is what a service check established for a request that proceeds.
type packServiceCoverage string

const (
	packServiceCovered     packServiceCoverage = "clean"
	packServiceDegraded    packServiceCoverage = "degraded"
	packServiceUnsupported packServiceCoverage = "unsupported"
)

const packServiceCoverageHeader = "X-Yabanin-Service-Coverage"

// packServiceReason is the content-free cause of a refused chat request.
type packServiceReason string

const (
	packServiceRefusalMatch        packServiceReason = "pack_service_match"
	packServiceRefusalInvalidReply packServiceReason = "pack_service_invalid_reply"
	packServiceRefusalTimeout      packServiceReason = "pack_service_timeout"
	packServiceRefusalUnavailable  packServiceReason = "pack_service_unavailable"
	packServiceRefusalUnsupported  packServiceReason = "pack_service_unsupported"
)

// packServiceRefusal is the terminal answer of a mandatory service check.
type packServiceRefusal struct {
	reason  packServiceReason
	status  int
	errType string
	message string
}

func (r *packServiceRefusal) Error() string { return "pack service: " + string(r.reason) }

// packServiceAssignment is the service an organization's verified profile selected.
type packServiceAssignment struct {
	decl  profile.ServiceDecl
	types []string
}

// packServiceRuntime is the startup snapshot of installed service checks. It is
// built whole or not at all, and read-only afterwards.
type packServiceRuntime struct {
	services    *resolver.ServiceResolver
	transport   *packServiceTransport
	planner     packServicePlanner
	credentials map[string]func() (string, error)
	// assignments holds one entry per bound organization with a selected check.
	assignments map[string]packServiceAssignment
}

// packServiceAdmissionFor selects the controller that admits paid service hops. A
// gateway without reservations has none, which refuses every hop before dispatch.
var packServiceAdmissionFor = func(gw *gateway) packServiceAdmission {
	if gw.admission == nil {
		return nil
	}
	return gw.admission
}

// packServiceTransportFor builds the guarded transport shared by the snapshot, with
// the allow-list it re-checks at every dial. The indirection lets a test point the
// dialer at a local service sink.
var packServiceTransportFor = newPackServiceTransport

// loadPackServiceAssignments installs the operator-pinned service programs and
// then the bindings snapshot: every binding together with its credential and
// verified assignment, or no runtime. Unset files install nothing.
func loadPackServiceAssignments(w *gatewayWiring, gw *gateway) error {
	pinned, err := loadPackServicePrograms(w.cfg, w.l)
	if err != nil {
		return err
	}
	gw.packPrograms = pinned
	rows, err := w.cfg.PackServices()
	if err != nil {
		return fmt.Errorf("pack services: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	rt, err := buildPackServiceRuntime(w, gw, rows)
	if err != nil {
		return err
	}
	gw.packServices = rt
	w.l.Info("pack service assignments installed", "bindings", len(rows), "organizations", len(rt.assignments))
	return nil
}

func buildPackServiceRuntime(w *gatewayWiring, gw *gateway, rows []config.PackService) (*packServiceRuntime, error) {
	assignments, err := packServiceAssignments(gw.verticalReg, gw.packPrograms, rows)
	if err != nil {
		return nil, err
	}
	services, err := resolver.NewServiceResolver(rows, packServiceGrant(assignments, rows), time.Now)
	if err != nil {
		return nil, fmt.Errorf("pack services: %w", err)
	}
	credentials, err := loadPackServiceCredentials(w.cfg.PackServiceCredentialsDir(), rows)
	if err != nil {
		return nil, err
	}
	allowed, err := w.cfg.PackServiceAllowedOrigins()
	if err != nil {
		return nil, fmt.Errorf("pack services: %w", err)
	}
	return &packServiceRuntime{
		services: services, transport: packServiceTransportFor(allowed), credentials: credentials, assignments: assignments,
		planner: packServicePlanner{resolve: services.ResolveService, admission: packServiceAdmissionFor(gw), prices: packServicePrices(gw.unitPricer)},
	}, nil
}

func packServicePrices(pricer pricing.UnitPricer) *pricing.UnitFilePricer {
	units, _ := pricer.(*pricing.UnitFilePricer)
	return units
}

// packServiceAssignments resolves each bound organization's selected check from its
// enabled profiles and pinned programs. Several selected checks for one organization
// refuse the snapshot.
func packServiceAssignments(reg *verticals.Registry, pinned packServicePrograms, rows []config.PackService) (map[string]packServiceAssignment, error) {
	out := make(map[string]packServiceAssignment, len(rows))
	for _, b := range rows {
		if _, done := out[b.OrgID]; done {
			continue
		}
		a, err := packServiceSelection(reg, pinned, b.OrgID)
		if err != nil {
			return nil, fmt.Errorf("pack services: organization %s: %w", b.OrgID, err)
		}
		if a.decl.ID != "" {
			out[b.OrgID] = a
		}
	}
	return out, nil
}

var errPackServiceAmbiguous = errors.New("several service checks are assigned")

// packServiceSelection resolves the organization's selected check from its enabled
// profiles and then its pinned programs. A pinned program is never a vertical: it
// only declares the check a binding may be granted for.
func packServiceSelection(reg *verticals.Registry, pinned packServicePrograms, org string) (packServiceAssignment, error) {
	out, err := packServiceEnabledCheck(reg, org)
	if err != nil {
		return packServiceAssignment{}, err
	}
	for _, p := range pinned[org] {
		if p.ServiceCheck() == "" {
			continue
		}
		if out.decl.ID != "" {
			return packServiceAssignment{}, errPackServiceAmbiguous
		}
		out = packServiceAssignment{decl: packServiceDeclaration(p, p.ServiceCheck()), types: p.FindingTypes()}
	}
	return out, nil
}

// packServiceEnabledCheck returns the check the organization's enabled profiles
// select, skipping packs without a program and programs without a check.
func packServiceEnabledCheck(reg *verticals.Registry, org string) (packServiceAssignment, error) {
	var out packServiceAssignment
	if reg == nil {
		return out, nil
	}
	for _, id := range reg.EnabledFor(org) {
		holder, ok := reg.Get(id).(interface {
			Program() (*profile.Program, error)
		})
		if !ok {
			continue
		}
		p, err := holder.Program()
		if err != nil || p.ServiceCheck() == "" {
			continue
		}
		if out.decl.ID != "" {
			return packServiceAssignment{}, errPackServiceAmbiguous
		}
		out = packServiceAssignment{decl: packServiceDeclaration(p, p.ServiceCheck()), types: p.FindingTypes()}
	}
	return out, nil
}

func packServiceDeclaration(p *profile.Program, id string) profile.ServiceDecl {
	for _, s := range p.Services() {
		if s.ID == id {
			return s
		}
	}
	return profile.ServiceDecl{}
}

// packServiceGrant states what the verified assignment authorizes for a binding: its
// declaration and ceilings. Purpose, data class, recipient role and locations have
// no record independent of the endpoint file, so they pass through unchanged.
func packServiceGrant(assignments map[string]packServiceAssignment, rows []config.PackService) func(string, string) (resolver.ServiceGrant, bool) {
	bound := make(map[packServiceBindingKey]config.PackService, len(rows))
	for _, b := range rows {
		bound[packServiceBindingKey{b.OrgID, b.ID}] = b
	}
	return func(org, id string) (resolver.ServiceGrant, bool) {
		a, ok := assignments[org]
		b := bound[packServiceBindingKey{org, id}]
		if !ok || a.decl.ID != id {
			return resolver.ServiceGrant{}, false
		}
		return resolver.ServiceGrant{Declaration: a.decl, Purpose: b.Purpose, DataClass: b.DataClass,
			RecipientRole: b.RecipientRole, Locations: []string{b.ProcessingLocation, b.StorageLocation}}, true
	}
}

// loadPackServiceCredentials reads one bearer token per referenced credential_ref. A
// missing or malformed token refuses the whole snapshot; nothing is read per request.
func loadPackServiceCredentials(dir string, rows []config.PackService) (map[string]func() (string, error), error) {
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return nil, errors.New("pack services: credentials directory unavailable")
	}
	defer func() { _ = root.Close() }()
	out := make(map[string]func() (string, error), len(rows))
	for _, b := range rows {
		if _, done := out[b.CredentialRef]; done {
			continue
		}
		raw, err := packfile.ReadRegular(root, b.CredentialRef)
		token := strings.TrimSpace(string(raw))
		if err != nil || !packServiceBearerToken.MatchString(token) {
			return nil, fmt.Errorf("pack services: credential %q unavailable or invalid", b.CredentialRef)
		}
		out[b.CredentialRef] = func() (string, error) { return token, nil }
	}
	return out, nil
}

// packServiceContext offers the installed checks to the organization's assigned
// program. Without a runtime nothing is offered, so the program's refusal stands.
func (gw *gateway) packServiceContext(ctx context.Context, cc *chatContext) context.Context {
	if gw.packServices == nil {
		return ctx
	}
	return profile.WithServiceCheck(ctx, func(ctx context.Context, decl profile.ServiceDecl, in verticals.Request) error {
		return gw.runPackServiceCheck(ctx, cc, decl, in)
	})
}

// runPackServiceCheck discharges one declared service check for a chat request. A
// mandatory assignment answers a *packServiceRefusal; an advisory one only records
// its coverage and never decides the request.
func (gw *gateway) runPackServiceCheck(ctx context.Context, cc *chatContext, decl profile.ServiceDecl, in verticals.Request) error {
	coverage, refusal := gw.packServiceCheck(ctx, cc, decl, in)
	if refusal != nil {
		metrics.VerticalChatOutcomesTotal.WithLabelValues("denied").Inc()
		cc.l.Warn("mandatory service check refused the request", "org_id", in.OrgID, "service_id", decl.ID, "reason", string(refusal.reason))
		return refusal
	}
	cc.w.Header().Set(packServiceCoverageHeader, string(coverage))
	if coverage != packServiceCovered {
		metrics.VerticalChatOutcomesTotal.WithLabelValues("annotated").Inc()
		cc.l.Warn("service check without coverage", "org_id", in.OrgID, "service_id", decl.ID, "coverage", string(coverage))
	}
	return nil
}

// packServiceCheck classifies one check: the coverage of a request that proceeds,
// or the refusal a mandatory assignment answers.
func (gw *gateway) packServiceCheck(ctx context.Context, cc *chatContext, decl profile.ServiceDecl, in verticals.Request) (packServiceCoverage, *packServiceRefusal) {
	if !packServiceSupports(gw.cfg.VerifiedChatOnly, cc) {
		return packServiceUnsupported, packServiceMandatory(decl, packServiceUnsupportedRefusal(gw.cfg.VerifiedChatOnly))
	}
	out, err := gw.dispatchPackService(ctx, cc, decl, in)
	coverage, reason := packServiceVerdict(out, err)
	if reason != "" {
		// A finding and a failure both leave an advisory check without clean coverage.
		return packServiceDegraded, packServiceMandatory(decl, newPackServiceRefusal(reason))
	}
	return coverage, nil
}

// packServiceMandatory keeps a refusal for a mandatory assignment only.
func packServiceMandatory(decl profile.ServiceDecl, refusal *packServiceRefusal) *packServiceRefusal {
	if decl.Effect != "mandatory" {
		return nil
	}
	return refusal
}

// packServiceVerdict maps a send onto coverage and, when nothing was proved, its cause.
func packServiceVerdict(out packServiceOutcome, err error) (packServiceCoverage, packServiceReason) {
	switch {
	case err != nil:
		return "", packServiceRefusalUnavailable
	case out.state == packServiceSucceeded && out.match == packServiceMatchNone:
		return packServiceCovered, ""
	case out.state == packServiceSucceeded:
		return "", packServiceRefusalMatch
	case errors.Is(out.err, context.DeadlineExceeded):
		return "", packServiceRefusalTimeout
	case out.state == packServiceRefused:
		return "", packServiceRefusalUnavailable
	}
	return "", packServiceRefusalInvalidReply
}

func newPackServiceRefusal(reason packServiceReason) *packServiceRefusal {
	switch reason {
	case packServiceRefusalMatch:
		return &packServiceRefusal{reason, http.StatusForbidden, apierrors.ErrorCodePermissionDenied,
			"request blocked: the mandatory service check reported a match"}
	case packServiceRefusalTimeout:
		return &packServiceRefusal{reason, http.StatusServiceUnavailable, apierrors.ErrorCodeServiceUnavailable,
			"the mandatory service check timed out"}
	case packServiceRefusalInvalidReply:
		return &packServiceRefusal{reason, http.StatusServiceUnavailable, apierrors.ErrorCodeServiceUnavailable,
			"the mandatory service check received no valid service reply"}
	}
	return &packServiceRefusal{reason, http.StatusServiceUnavailable, apierrors.ErrorCodeServiceUnavailable,
		"the mandatory service check is unavailable"}
}

// packServiceUnsupportedRefusal explains why no binding can check this request: its
// shape is the client's to change; verified chat mode is a deployment condition.
func packServiceUnsupportedRefusal(verified bool) *packServiceRefusal {
	if verified {
		return &packServiceRefusal{packServiceRefusalUnsupported, http.StatusServiceUnavailable, apierrors.ErrorCodeServiceUnavailable,
			"service checks are not available in verified chat mode"}
	}
	return &packServiceRefusal{packServiceRefusalUnsupported, http.StatusBadRequest, apierrors.ErrorCodeInvalidRequest,
		"streaming, tools and media cannot be checked by the mandatory service check"}
}

// packServiceSupports reports whether the chat_input_text channel covers the request:
// plain buffered text, in a gateway that is not restricted to verified chat.
func packServiceSupports(verified bool, cc *chatContext) bool {
	return !verified && !cc.req.Stream && packServicePlainText(cc.body)
}

// packServicePlainText reports a request whose input is text only: string message
// content, no declared or returned tools.
func packServicePlainText(body []byte) bool {
	var req struct {
		Tools     json.RawMessage `json:"tools"`
		Functions json.RawMessage `json:"functions"`
		Messages  []struct {
			Role      string          `json:"role"`
			Content   json.RawMessage `json:"content"`
			ToolCalls json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &req) != nil || !packServiceEmpty(req.Tools) || !packServiceEmpty(req.Functions) {
		return false
	}
	for _, m := range req.Messages {
		if m.Role == "tool" || !packServiceEmpty(m.ToolCalls) || (!packServiceEmpty(m.Content) && m.Content[0] != '"') {
			return false
		}
	}
	return true
}

func packServiceEmpty(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "[]" || string(raw) == "null"
}

// dispatchPackService plans, admits and sends one service hop and settles it
// whatever the send proved. A nil error means the send ran; err otherwise states
// that nothing was dispatched.
func (gw *gateway) dispatchPackService(ctx context.Context, cc *chatContext, decl profile.ServiceDecl, in verticals.Request) (packServiceOutcome, error) {
	rt := gw.packServices
	scopes := budget.Request{OrgID: in.OrgID, TeamID: cc.teamID, AgentID: cc.agentID, SessionKeyID: headerSessionKeyID(cc.r)}
	prepared, plan, err := rt.planner.prepare(ctx, decl, in, scopes)
	if err != nil {
		return packServiceOutcome{}, err
	}
	binding := prepared.binding
	validate := packServiceValidator(decl, binding, in.Prompt, rt.assignments[in.OrgID].types)
	parent := withInvocationIdentity(ctx, packServiceParent(cc, binding.OrgID))
	hop, out, err := gw.beginPackServiceHop(parent, plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		return sendPackServiceRequest(ctx, rt.transport, prepared, permit, rt.credentials[binding.CredentialRef], validate)
	})
	if err != nil {
		return out, err
	}
	gw.settlePackService(ctx, hop, decl.ID)
	return out, nil
}

// settlePackService records the hop's terminal whatever the send proved. A failed
// commit stays with the reconciler and never changes the send's verdict.
func (gw *gateway) settlePackService(ctx context.Context, hop *packServiceHop, serviceID string) {
	if err := hop.finishPackServiceHop(ctx); err != nil {
		gw.log.Error("pack service settlement failed", "error", err, "service_id", serviceID)
	}
}

// packServiceValidator proves a reply against the declaration, the binding revision
// and the exact text that was sealed into the request.
func packServiceValidator(decl profile.ServiceDecl, binding resolver.ServiceBinding, text string, allowedTypes []string) func(context.Context, []byte) (packServiceMatch, error) {
	return func(_ context.Context, reply []byte) (packServiceMatch, error) {
		found, err := profile.ValidateServiceReply(reply, decl, binding.Revision, text, allowedTypes, binding.ReplyByteCap)
		if err != nil {
			return 0, err
		}
		if found {
			return packServiceMatchFound, nil
		}
		return packServiceMatchNone, nil
	}
}

// packServiceParent spells the chat request's identity with the binding's canonical
// organization so the hop is admitted under the bound tenant.
func packServiceParent(cc *chatContext, org string) *invocationIdentity {
	p := cc.invocation
	if p == nil || p.orgID == org {
		return p
	}
	if id, err := uuid.Parse(p.orgID); err != nil || id.String() != org {
		return p
	}
	return newInvocationIdentity(org, p.clientRequestID, p.sessionID, p.apiKeyID, p.sessionKeyID, p.modelRequested)
}
