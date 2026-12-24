package mcpagg

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"golang.org/x/net/http/httpguts"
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
	return p.authorizeSnapshot(ctx, c, engine)
}

func (p *Proxy) authorizeSnapshot(ctx context.Context, c *invokeCall, engine *toolpolicy.Engine) (ApprovalAuthorization, error) {
	if err := ctx.Err(); err != nil {
		return ApprovalAuthorization{}, err
	}
	tx, err := p.store.beginApprovalSnapshot(ctx)
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	verdict, err := p.readApprovalSnapshot(ctx, tx, c, engine)
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ApprovalAuthorization{}, err
	}
	if err := ctx.Err(); err != nil {
		return ApprovalAuthorization{}, err
	}
	return verdict, nil
}

func (s *Store) beginApprovalSnapshot(ctx context.Context) (pgx.Tx, error) {
	db, ok := s.db.(interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	})
	if !ok {
		return nil, errors.New("mcpagg: approval authorization requires a snapshot store")
	}
	return db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
}

func (p *Proxy) readApprovalSnapshot(ctx context.Context, tx pgx.Tx, c *invokeCall, engine *toolpolicy.Engine) (ApprovalAuthorization, error) {
	store := NewStore(tx)
	srv, err := store.GetEnabled(ctx, c.orgID, c.req.Server)
	if errors.Is(err, ErrNotFound) {
		return ApprovalAuthorization{}, nil
	}
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	c.srv = srv
	grantRef, err := store.approvalGrantRef(ctx, c)
	if err != nil || grantRef == "" {
		return ApprovalAuthorization{}, err
	}
	return p.evaluateApprovalPolicy(ctx, tx, c, engine, grantRef)
}

func (c *invokeCall) hasApprovalScope() bool {
	return c.orgID != "" && c.id.AgentID != "" && c.req.Server != "" && c.req.Tool != ""
}

func (s *Store) approvalGrantRef(ctx context.Context, c *invokeCall) (string, error) {
	rows, count, err := s.delegationGrants(ctx, approvalChainSQL, c.orgID, c.id.AgentID)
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

func (p *Proxy) evaluateApprovalPolicy(ctx context.Context, tx pgx.Tx, c *invokeCall, engine *toolpolicy.Engine, grantRef string) (ApprovalAuthorization, error) {
	args := approvalParams(c.req.Params)
	d, err := engine.DecideFreshInTx(ctx, tx, c.orgID, c.id.AgentID, c.srv.Name, c.req.Tool, args)
	if err != nil || d.Revision == "" {
		return ApprovalAuthorization{Binding: ApprovalBinding{GrantRef: grantRef}}, err
	}
	wireArgs, err := c.encodeApprovedCall(args)
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	d.Allowed = d.AllowsArgs(wireArgs)
	return p.finishApprovalDecision(c, engine, d, grantRef, args, wireArgs)
}

func (p *Proxy) finishApprovalDecision(c *invokeCall, engine *toolpolicy.Engine, d toolpolicy.FreshDecision, grantRef string, args, wireArgs json.RawMessage) (ApprovalAuthorization, error) {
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
	return c.approvalVerdict(grantRef, args, wireArgs)
}

func (c *invokeCall) approvalVerdict(grantRef string, args, wireArgs json.RawMessage) (ApprovalAuthorization, error) {
	srv := *c.srv
	srv.CreatedAt, srv.UpdatedAt = srv.CreatedAt.UTC(), srv.UpdatedAt.UTC()
	revision, err := approvalRef("mcp-policy-v1:", struct {
		ToolPolicy string
		Connection Server
	}{c.freshPolicy.Revision, srv})
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	argSum, wireSum := sha256.Sum256(args), sha256.Sum256(wireArgs)
	callRef, err := approvalRef("mcp-call-v2:", []string{
		c.orgID, c.id.AgentID, c.id.AgentName, c.id.TeamID, c.req.Server, c.req.Tool,
		hex.EncodeToString(argSum[:]), hex.EncodeToString(wireSum[:]),
	})
	if err != nil {
		return ApprovalAuthorization{}, err
	}
	return ApprovalAuthorization{Allowed: c.freshPolicy.Allowed, Binding: ApprovalBinding{
		PolicyRevision: revision, GrantRef: grantRef, CallRef: callRef,
	}}, nil
}

func (c *invokeCall) encodeApprovedCall(args json.RawMessage) (json.RawMessage, error) {
	body, err := encodeRPC("tools/call", toolRPCParams(c.req.Tool, args))
	if err != nil {
		return nil, err
	}
	var encoded struct {
		Params struct {
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &encoded); err != nil {
		return nil, err
	}
	c.approvedBody = body
	return encoded.Params.Arguments, nil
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
	if !current.Allowed || ctx.Err() != nil {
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
	return p.prepareApprovedRequest(ctx, c)
}

func (p *Proxy) prepareApprovedRequest(ctx context.Context, c *invokeCall) (string, error) {
	req, err := newRPCRequest(ctx, c.srv.URL, io.NopCloser(bytes.NewReader(c.approvedBody)), c.id, c.credHeaders)
	if err != nil {
		return p.refuseApproval(ctx, c, ErrCodeApprovalDenied)
	}
	req.ContentLength = int64(len(c.approvedBody))
	fresh := *c
	if outcome, err := p.checkApproval(ctx, &fresh); err != nil {
		return outcome, err
	}
	if !bytes.Equal(c.approvedBody, fresh.approvedBody) {
		return p.refuseApproval(ctx, c, ErrCodeApprovalStale)
	}
	if ctx.Err() != nil {
		return p.refuseApproval(ctx, c, ErrCodeApprovalDenied)
	}
	c.approvedRequest = req
	return "", nil
}

func verifiedApprovalCredential(mode, level string, headers map[string][]string) bool {
	want := CredLevelServer
	if mode == CredModeDelegated {
		want = CredLevelUser
	}
	if level != want || len(headers) == 0 {
		return false
	}
	for name, values := range headers {
		if !approvedHeader(name, values) {
			return false
		}
	}
	return true
}

func approvedHeader(name string, values []string) bool {
	if !httpguts.ValidHeaderFieldName(name) || len(values) == 0 {
		return false
	}
	name = http.CanonicalHeaderKey(name)
	switch name {
	case "Idempotency-Key", "X-Idempotency-Key", "Host", "Content-Type", "Content-Encoding", "Content-Length",
		"Transfer-Encoding", "Trailer", "Connection", "Upgrade", "Expect", "Proxy-Authorization":
		return false
	}
	return !strings.HasPrefix(name, "X-Yabanin-") && !slices.ContainsFunc(values, func(v string) bool {
		return strings.TrimSpace(v) == "" || !httpguts.ValidHeaderFieldValue(v)
	})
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
