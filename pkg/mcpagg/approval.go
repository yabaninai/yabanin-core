package mcpagg

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

const (
	// ErrCodeApprovalStale means the expected binding no longer matches.
	ErrCodeApprovalStale = "mcp_approval_stale"
	// ErrCodeApprovalDenied means a current authorization could not be established.
	ErrCodeApprovalDenied = "mcp_approval_denied"
)

// ApprovalBinding pins a concrete call to a policy/connection revision and
// the exact grant chain. All fields must come from the original authorization.
// The binding is a precondition, not proof of human approval.
type ApprovalBinding struct {
	PolicyRevision string
	GrantRef       string
	CallRef        string
}

// ApprovalAuthorization is the current explicit verdict and binding for a call.
// A missing grant or policy is denied; a store or evaluation error also denies.
type ApprovalAuthorization struct {
	Allowed bool
	Binding ApprovalBinding
}

// AuthorizeForApproval checks a verified agent's concrete MCP call without
// caching or egress. The proxy must be wired with a *toolpolicy.Engine as its
// ToolGuard. It does not resolve external credentials or consume approvals.
func (p *Proxy) AuthorizeForApproval(ctx context.Context, orgID string, id Identity, req InvokeRequest) (ApprovalAuthorization, error) {
	c := invokeCall{orgID: orgID, id: id, req: req}
	return p.approvalAuthorization(ctx, &c)
}

// InvokeApproved dispatches only when the complete binding still matches.
// Unlike Invoke, an empty binding is an error, not a legacy invocation.
func (p *Proxy) InvokeApproved(ctx context.Context, orgID string, id Identity, req InvokeRequest, expected ApprovalBinding) (json.RawMessage, error) {
	return p.invoke(ctx, orgID, id, req, &expected)
}

func (p *Proxy) approvalAuthorization(ctx context.Context, c *invokeCall) (ApprovalAuthorization, error) {
	engine, ok := p.guard.(*toolpolicy.Engine)
	if !ok || engine == nil || p.store == nil {
		return ApprovalAuthorization{}, errors.New("mcpagg: approval authorization is not configured")
	}
	if !c.hasApprovalScope() {
		return ApprovalAuthorization{}, errors.New("mcpagg: approval authorization requires a concrete call scope")
	}
	srv, err := p.store.GetEnabled(ctx, c.orgID, c.req.Server)
	if errors.Is(err, ErrNotFound) {
		return ApprovalAuthorization{}, nil
	}
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	c.srv = srv
	grantRef, err := p.approvalGrantRef(ctx, c)
	if err != nil || grantRef == "" {
		return ApprovalAuthorization{}, err
	}
	return p.evaluateApprovalPolicy(ctx, c, engine, grantRef)
}

func (c *invokeCall) hasApprovalScope() bool {
	return c.orgID != "" && c.id.AgentID != "" && c.req.Server != "" && c.req.Tool != ""
}

func (p *Proxy) approvalGrantRef(ctx context.Context, c *invokeCall) (string, error) {
	rows, count, err := p.store.delegationGrants(ctx, approvalChainSQL, c.orgID, c.id.AgentID)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil || count == 0 || !toolAllowed(c.srv.AllowedTools, c.req.Tool) {
		return "", err
	}
	grants := slices.DeleteFunc(rows, func(g chainGrantJSON) bool { return g.Server != c.req.Server })
	if len(grants) != count {
		return "", nil
	}
	slices.SortFunc(grants, func(a, b chainGrantJSON) int { return cmp.Compare(a.Depth, b.Depth) })
	for i, g := range grants {
		if !g.allowsApproval(i, c.req.Tool) {
			return "", nil
		}
		grants[i].UpdatedAt = g.UpdatedAt.UTC()
	}
	if grants[0].Agent != c.id.AgentID {
		return "", nil
	}
	return approvalRef("mcp-grants-v1:", grants)
}

func (g chainGrantJSON) allowsApproval(depth int, tool string) bool {
	return g.Depth == depth && g.ID != "" && g.Agent != "" &&
		slices.Contains(g.Actions, GrantActionInvoke) && toolAllowed(g.Tools, tool)
}

func (p *Proxy) evaluateApprovalPolicy(ctx context.Context, c *invokeCall, engine *toolpolicy.Engine, grantRef string) (ApprovalAuthorization, error) {
	args := approvalParams(c.req.Params)
	d, err := engine.DecideFresh(ctx, c.orgID, c.id.AgentID, c.srv.Name, c.req.Tool, args)
	if err != nil || d.Revision == "" {
		return ApprovalAuthorization{Binding: ApprovalBinding{GrantRef: grantRef}}, err
	}
	mode, err := normalizeCredMode(c.srv.CredentialMode)
	if err != nil {
		return ApprovalAuthorization{Binding: ApprovalBinding{GrantRef: grantRef}}, err
	}
	if credModeConstrained(d.CredentialMode) && credModeConstrained(mode) && mode != d.CredentialMode {
		d.Allowed = false
	}
	if credModeConstrained(d.CredentialMode) {
		mode = d.CredentialMode
	}
	if !p.approvalModeVerified(engine, mode) {
		d.Allowed = false
	}
	c.freshPolicy, c.credMode = d, mode
	return c.approvalVerdict(grantRef, args)
}

func (c *invokeCall) approvalVerdict(grantRef string, args json.RawMessage) (ApprovalAuthorization, error) {
	srv := *c.srv
	srv.CreatedAt, srv.UpdatedAt = srv.CreatedAt.UTC(), srv.UpdatedAt.UTC()
	revision, err := approvalRef("mcp-policy-v1:", struct {
		ToolPolicy string
		Connection Server
	}{c.freshPolicy.Revision, srv})
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	argSum := sha256.Sum256(args)
	callRef, err := approvalRef("mcp-call-v1:", []string{
		c.orgID, c.id.AgentID, c.req.Server, c.req.Tool, hex.EncodeToString(argSum[:]),
	})
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	return ApprovalAuthorization{Allowed: c.freshPolicy.Allowed, Binding: ApprovalBinding{
		PolicyRevision: revision, GrantRef: grantRef, CallRef: callRef,
	}}, nil
}

func approvalParams(args json.RawMessage) json.RawMessage {
	if len(args) == 0 {
		return json.RawMessage(`{}`)
	}
	return args
}

func approvalRef(domain string, value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", errors.New("mcpagg: cannot encode approval binding")
	}
	sum := sha256.Sum256(encoded)
	return domain + hex.EncodeToString(sum[:]), nil
}

func (p *Proxy) checkApproval(ctx context.Context, c *invokeCall) (string, error) {
	if c.expected.PolicyRevision == "" || c.expected.GrantRef == "" || c.expected.CallRef == "" {
		return p.refuseApproval(ctx, c, ErrCodeApprovalDenied)
	}
	current, err := p.approvalAuthorization(ctx, c)
	if err != nil {
		return p.refuseApproval(ctx, c, ErrCodeApprovalDenied)
	}
	if current.Binding != *c.expected {
		return p.refuseApproval(ctx, c, ErrCodeApprovalStale)
	}
	if !current.Allowed {
		return p.refuseApproval(ctx, c, ErrCodeApprovalDenied)
	}
	return "", nil
}

func (p *Proxy) prepareApprovedCredential(ctx context.Context, c *invokeCall) (string, error) {
	if !bytes.Equal(c.params, approvalParams(c.req.Params)) {
		return p.refuseApproval(ctx, c, ErrCodeApprovalStale)
	}
	if outcome, err := p.invokeResolveCredential(ctx, c); err != nil {
		return outcome, err
	}
	if credModeConstrained(c.credMode) && len(c.credHeaders) == 0 {
		return p.refuseApproval(ctx, c, ErrCodeApprovalDenied)
	}
	fresh := *c
	return p.checkApproval(ctx, &fresh)
}

func (p *Proxy) approvalModeVerified(engine *toolpolicy.Engine, mode string) bool {
	if p.creds == nil {
		return !credModeConstrained(mode)
	}
	// Auto can switch to a more privileged layer after approval.
	if !credModeConstrained(mode) {
		return false
	}
	if _, ok := p.creds.(LevelAwareCredSource); !ok {
		return false
	}
	switch policy := p.modePolicy.(type) {
	case nil:
		return true
	case *ToolpolicyCredModes:
		return policy != nil && policy.engine == engine
	default:
		return false
	}
}

func (p *Proxy) refuseApproval(ctx context.Context, c *invokeCall, code string) (string, error) {
	var server, url string
	if c.srv != nil {
		server, url = c.srv.Name, c.srv.URL
	}
	p.auditDone(ctx, c.orgID, c.id, server, c.req.Tool, nil, code, 0, 0, c.start, url)
	return code, &InvokeError{Code: code, Message: "approved MCP invocation could not be authorized"}
}
