package adminstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RequestToolCall is one tool/function call recorded for the request in the
// tool_calls table. loggerd extracts the names from the PRE-truncation
// upstream sample, so this list stays authoritative where the stored
// upstream_response snapshot is cut short (streamed reasoning can push the
// tool-call fragments past the 4000-char storage cap). The table holds one
// row per distinct tool name — arguments are NOT recorded there; the
// inspector enriches them from the sample when it survived.
type RequestToolCall struct {
	ToolName string `json:"tool_name"`
}

// RequestToolCallInvocation is one tool-call OCCURRENCE with its reassembled
// arguments, from the tool_call_invocations table (0014). loggerd extracts
// these from the PRE-truncation upstream sample, so the arguments survive
// even when the stored snapshot is cut before the fragments. CallID and
// Arguments are nil when absent (provider omitted the id; args never
// captured or empty).
type RequestToolCallInvocation struct {
	Seq       int     `json:"seq"`
	CallID    *string `json:"call_id"`
	ToolName  string  `json:"tool_name"`
	Arguments *string `json:"arguments"`
}

// RequestPayloadAccess is the authorization result supplied by the API
// boundary. Direct store consumers retain the trusted legacy call form.
type RequestPayloadAccess struct {
	UserID          string
	Grant           bool
	Originals       bool
	DenyOwnHistory  bool
	SubjectType     RequestPayloadSubjectType
	AgentID         string
	APIKeyID        string
	OrgWideMetadata bool
	// Delegated marks that the non-human subject acts under a live principal
	// delegation (N04-P05 T03). When set with AgentID, request rows are pinned
	// to that subject's own attribution (agent_id = AgentID) and Grant may add
	// the payload scope for exactly those rows. Originals are never implied —
	// requests.read_originals is not delegatable.
	Delegated bool
}

// RequestPayloadSubjectType distinguishes people from autonomous principals.
type RequestPayloadSubjectType string

const (
	// RequestPayloadHuman denotes a person authenticated as themselves.
	RequestPayloadHuman RequestPayloadSubjectType = "human"
	// RequestPayloadAgent denotes an autonomous agent principal.
	RequestPayloadAgent RequestPayloadSubjectType = "agent"
	// RequestPayloadCI denotes a CI principal.
	RequestPayloadCI RequestPayloadSubjectType = "ci"
	// RequestPayloadAPIKey denotes a service principal authenticated by key.
	RequestPayloadAPIKey RequestPayloadSubjectType = "api_key"
)

// RequestPayloadSubject is set by an authenticated ingress when it knows the
// non-human source identity. API keys and CI/agent keys never inherit a human's
// request history, even if request_logs.user_id contains their issuer.
type RequestPayloadSubject struct {
	Type     RequestPayloadSubjectType
	AgentID  string
	APIKeyID string
}

type requestPayloadSubjectKey struct{}
type requestPayloadDenyOwnHistoryKey struct{}

// WithRequestPayloadSubject marks an authenticated non-human principal.
func WithRequestPayloadSubject(ctx context.Context, subject RequestPayloadSubject) context.Context {
	return context.WithValue(ctx, requestPayloadSubjectKey{}, subject)
}

// RequestPayloadSubjectFromContext returns the marked request subject.
func RequestPayloadSubjectFromContext(ctx context.Context) (RequestPayloadSubject, bool) {
	subject, ok := ctx.Value(requestPayloadSubjectKey{}).(RequestPayloadSubject)
	return subject, ok
}

// WithRequestPayloadDenyOwnHistory is the explicit policy extension point for
// denying a human access to their own history. It overrides grants and roles.
func WithRequestPayloadDenyOwnHistory(ctx context.Context, denied bool) context.Context {
	return context.WithValue(ctx, requestPayloadDenyOwnHistoryKey{}, denied)
}

// RequestPayloadDenyOwnHistoryFromContext reports the explicit deny policy.
func RequestPayloadDenyOwnHistoryFromContext(ctx context.Context) bool {
	denied, _ := ctx.Value(requestPayloadDenyOwnHistoryKey{}).(bool)
	return denied
}

type requestPayloadAccessKey struct{}

// resolveDelegatedRowAccess is the pure row-level decision for a delegated
// subject (N04-P05 T03). delegated = the access is pinned to the subject's
// own attribution; payload = the payload columns may be selected for exactly
// those rows (the handler sets Grant only when the delegation carries the
// payload scope). An explicit deny overrides the delegation, and originals
// are never implied (they are gated separately by RequestPayloadAccess.
// Originals, which no delegation can set).
func resolveDelegatedRowAccess(access RequestPayloadAccess) (delegated, payload bool) {
	human := access.SubjectType == "" || access.SubjectType == RequestPayloadHuman
	delegated = !human && access.Delegated && access.AgentID != ""
	return delegated, access.Grant && !access.DenyOwnHistory
}

// WithRequestPayloadAccess carries the API's fail-closed decision into the
// store without changing the stable Store interface used by other consumers.
func WithRequestPayloadAccess(ctx context.Context, access RequestPayloadAccess) context.Context {
	return context.WithValue(ctx, requestPayloadAccessKey{}, access)
}

// RequestPayloadAccessFromContext returns the boundary decision when present.
func RequestPayloadAccessFromContext(ctx context.Context) (RequestPayloadAccess, bool) {
	access, ok := ctx.Value(requestPayloadAccessKey{}).(RequestPayloadAccess)
	return access, ok
}

// RequestDetail is one request_logs row in full, as returned to the request
// explorer detail view (PO-04). Response is the stored (redacted/truncated)
// response snapshot as raw JSON; PromptHash is the one-way prompt hash. The
// request body is intentionally NOT stored (privacy by design, PH.1), so this
// struct has no request-body field and the UI must not claim one.
type RequestDetail struct {
	RequestID            string          `json:"request_id"`
	OrgID                string          `json:"org_id"`
	ModelRequested       string          `json:"model_requested"`
	ModelUsed            string          `json:"model_used"`
	UpstreamURL          string          `json:"upstream_url,omitempty"`
	Method               string          `json:"method"`
	StatusCode           int             `json:"status_code"`
	DurationMs           int64           `json:"duration_ms"`
	TokensIn             int64           `json:"tokens_in"`
	TokensOut            int64           `json:"tokens_out"`
	Error                string          `json:"error,omitempty"`
	CreatedAt            json.RawMessage `json:"created_at"`
	PromptHash           string          `json:"prompt_hash,omitempty"`
	Response             json.RawMessage `json:"response,omitempty"`
	UpstreamRequest      json.RawMessage `json:"upstream_request,omitempty"`
	UpstreamResponse     json.RawMessage `json:"upstream_response,omitempty"`
	CacheHitType         string          `json:"cache_hit_type,omitempty"`
	Counterfactual       float64         `json:"counterfactual_cost_usd"`
	CostUSD              float64         `json:"cost_in_usd"`
	ClassifierClass      string          `json:"classifier_class,omitempty"`
	ClassifierConfidence float32         `json:"classifier_confidence,omitempty"`
	ClassifierSource     string          `json:"classifier_source,omitempty"`
	TierUsed             string          `json:"tier_used,omitempty"`
	ABGroup              string          `json:"ab_group,omitempty"`
	TaskID               string          `json:"task_id,omitempty"`
	AgentID              string          `json:"agent_id,omitempty"`
	SessionID            string          `json:"session_id,omitempty"`
	RoutingDecision      string          `json:"routing_decision,omitempty"`
	HomeRegion           string          `json:"home_region"`
	// Observability parity (Bifrost attempt trail). nil = unknown: legacy
	// rows predate the columns and non-streaming requests have no first
	// token — the API must not collapse that into a fake 0.
	FirstTokenMs *int64 `json:"first_token_ms"`
	AttemptCount *int64 `json:"attempt_count"`
	RetryCount   *int64 `json:"retry_count"`
	// Tool/function calls loggerd recorded for this request (distinct names
	// from the pre-truncation sample). Always a list — empty means "none
	// recorded", never null, so the contract is stable for clients.
	ToolCalls []RequestToolCall `json:"tool_calls"`
	// Per-occurrence tool calls with reassembled arguments (0014; rows exist
	// only for requests logged after that migration). Same always-a-list
	// contract as ToolCalls.
	ToolCallInvocations []RequestToolCallInvocation `json:"tool_call_invocations"`
	Labels              map[string]string           `json:"labels,omitempty"`
	// ResponseView is the parsed FIX-20 envelope of the processed,
	// client-facing response (nil for legacy rows, SQL NULL and anything
	// that is not a v1 model-response envelope — ParseResponseEnvelope
	// decides). The raw Response field is unchanged: audit surfaces keep
	// reading the verbatim column.
	ResponseView *RequestResponseView `json:"response_view,omitempty"`
}

// ErrRequestDetailWire reports a row that cannot be served in the shape the
// API documents; the message names the field.
var ErrRequestDetailWire = errors.New("request detail is outside its wire shape")

// MarshalJSON binds the wire contract of a detail row. Three columns are raw
// JSON and would otherwise be copied byte for byte: created_at, which every
// client reads as a string, must be one; a stored sample must be whole JSON
// when present; and the two tool lists are never null. A row outside that
// shape is an error, never a plausible-looking fact.
func (d RequestDetail) MarshalJSON() ([]byte, error) {
	wire := requestDetailWire(d)
	if wire.ToolCalls == nil {
		wire.ToolCalls = []RequestToolCall{}
	}
	if wire.ToolCallInvocations == nil {
		wire.ToolCallInvocations = []RequestToolCallInvocation{}
	}
	if err := wire.check(); err != nil {
		return nil, err
	}
	return json.Marshal(wire)
}

// requestDetailWire is RequestDetail without its MarshalJSON.
type requestDetailWire RequestDetail

// rawSamples are the columns the API serves as the JSON value they hold.
var rawSamples = []struct {
	name string
	at   func(d *requestDetailWire) json.RawMessage
}{
	{"response", func(d *requestDetailWire) json.RawMessage { return d.Response }},
	{"upstream_request", func(d *requestDetailWire) json.RawMessage { return d.UpstreamRequest }},
	{"upstream_response", func(d *requestDetailWire) json.RawMessage { return d.UpstreamResponse }},
}

// check reports the first field outside its documented shape: created_at a
// JSON string (never missing, null or another scalar), a stored sample whole
// JSON when present.
func (d *requestDetailWire) check() error {
	if kind := jsonKind(d.CreatedAt); kind != "string" {
		return fmt.Errorf("%w: created_at is %s, not a JSON string", ErrRequestDetailWire, kind)
	}
	for _, sample := range rawSamples {
		if raw := sample.at(d); len(raw) > 0 && !json.Valid(raw) {
			return fmt.Errorf("%w: %s is not whole JSON", ErrRequestDetailWire, sample.name)
		}
	}
	return nil
}

// jsonKind names the JSON value raw holds, or what is wrong with it.
func jsonKind(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "missing"
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "not JSON"
	}
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "a bool"
	case float64:
		return "a number"
	case string:
		return "string"
	case []any:
		return "an array"
	default:
		return "an object"
	}
}

// GetRequestDetail returns the full request_logs row for an org, scoped by
// org_id + request_id. A request belonging to a different org (or not found)
// returns ErrNotFound so the handler maps it to 404 without leaking existence.
func (s *Store) GetRequestDetail(ctx context.Context, orgID, requestID string) (*RequestDetail, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	return getRequestDetailOn(ctx, s.db, orgID, requestID)
}

// GetRequestDetailRow returns the full request_logs row addressed by the
// immutable row key (org-scoped): the exact-row identity the request list
// and the payload-grant binding use, so a redemption discloses the very row
// the grant was bound to even when several rows share the client
// correlation. Unknown, purged, or cross-org keys return ErrNotFound.
func (s *Store) GetRequestDetailRow(ctx context.Context, orgID string, rowKey int64) (*RequestDetail, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	return getRequestDetailOnKey(ctx, s.db, orgID, rowKey)
}

// ErrDetailRetentionUnavailable identifies a failed in-snapshot retention read.
var ErrDetailRetentionUnavailable = errors.New("request detail retention unavailable")

// GetRequestDetailOriginalsRow reads retention and the bound row in one snapshot.
func (s *Store) GetRequestDetailOriginalsRow(ctx context.Context, orgID string, rowKey int64) (*RequestDetail, error) {
	if s == nil || s.pool == nil {
		return nil, fmt.Errorf("request detail snapshot requires a database pool")
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin request detail snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	setting, err := getOrgOriginalRetentionOn(ctx, tx, orgID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDetailRetentionUnavailable, err)
	}
	if !setting.Effective {
		return nil, ErrOriginalRetentionDisabled
	}
	detail, err := getRequestDetailOnKey(ctx, tx, orgID, rowKey)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit request detail snapshot: %w", err)
	}
	return detail, nil
}

// GetRequestDetailRowInCorrelation returns the full request_logs row
// addressed by the immutable row key, scoped to the org AND the correlation
// the caller named (0028): the exact-row identity for API callers that
// selected a physical row out of a correlation-keyed list or link. A key
// that belongs to a different org, a different correlation of the same org,
// or that is unknown, purged or NULL-correlated returns ErrNotFound — the
// same no-existence-oracle 404 as every other detail miss.
func (s *Store) GetRequestDetailRowInCorrelation(ctx context.Context, orgID, requestID string, rowKey int64) (*RequestDetail, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	if requestID == "" {
		return nil, ErrNotFound
	}
	d, err := getRequestDetailOnKey(ctx, s.db, orgID, rowKey)
	if err != nil {
		return nil, err
	}
	// id is the primary key, so the load already resolved at most one row;
	// a correlation mismatch (stale link, hand-edited key) is simply not
	// this path's row. Equivalent to a compound predicate, without forking
	// the shared projection's parameter layout.
	if d.RequestID != requestID {
		return nil, ErrNotFound
	}
	return d, nil
}

// requestDetailRowSelect is the shared authorized detail projection. The
// WHERE clause is caller-supplied: $1 = org_id, $2 = the row identity (the
// client correlation for the legacy path, the immutable request_logs.id for
// the exact-row path), $3 = payload user id, $4 = payload grant, $5 =
// deny-own-history, $6 = owner-scope eligibility, $7 = originals. A delegated
// subject pin is appended as $8 by loadRequestDetail.
const requestDetailRowSelect = `
	SELECT COALESCE(request_id, ''),
	       COALESCE(org_id::text, ''),
	       COALESCE(model_requested, ''),
	       COALESCE(model_used, ''),
	       CASE WHEN NOT $5::boolean AND $7::boolean THEN COALESCE(upstream_url, '') ELSE '' END,
	       COALESCE(method, 'POST'),
	       status_code,
	       COALESCE(duration_ms, 0),
	       COALESCE(tokens_in, 0),
	       COALESCE(tokens_out, 0),
	       CASE WHEN NOT $5::boolean AND ($4::boolean OR ($6::boolean AND $3::text <> '' AND user_id::text = $3::text AND agent_id IS NULL AND api_key_id IS NULL)) THEN COALESCE(error, '') ELSE '' END,
	       to_jsonb(created_at),
	       COALESCE(prompt_hash, ''),
	       COALESCE(CASE WHEN NOT $5::boolean AND ($4::boolean OR ($6::boolean AND $3::text <> '' AND user_id::text = $3::text AND agent_id IS NULL AND api_key_id IS NULL)) THEN response ELSE NULL END, 'null'::jsonb),
	       CASE WHEN NOT $5::boolean AND $7::boolean THEN upstream_request ELSE NULL END,
	       CASE WHEN NOT $5::boolean AND $7::boolean THEN upstream_response ELSE NULL END,
	       COALESCE(cache_hit_type, ''),
	       COALESCE(counterfactual_cost_usd, 0),
	       COALESCE(cost_in_usd, 0),
	       COALESCE(classifier_class, ''),
	       COALESCE(classifier_confidence, 0),
	       COALESCE(classifier_source, ''),
	       COALESCE(tier_used, ''),
	       COALESCE(ab_group, ''),
	       COALESCE(task_id, ''),
	       COALESCE(agent_id::text, ''),
	       COALESCE(session_id::text, ''),
	       COALESCE(routing_decision, ''),
	       COALESCE(home_region, ''),
	       first_token_ms,
	       attempt_count,
	       retry_count,
	       COALESCE(labels, '{}'::jsonb), user_id::text, invocation_id::text
	FROM request_logs
	WHERE `

// getRequestDetailOn loads one authorized request detail on the given
// executor — the pool or an export snapshot transaction — addressed by the
// legacy correlation key (org_id + request_id). When several physical rows
// share the correlation (legitimate per 0028) the database picks one
// arbitrarily; that ambiguity is inherent to the correlation address itself.
func getRequestDetailOn(ctx context.Context, ex exportQueryRunner, orgID, requestID string) (*RequestDetail, error) {
	if orgID == "" || requestID == "" {
		return nil, ErrNotFound
	}
	return loadRequestDetail(ctx, ex, "org_id = $1::uuid AND request_id = $2", orgID, requestID, false)
}

// getRequestDetailOnKey loads one authorized request detail addressed by the
// immutable request_logs.id row key (org_id + id): the exact-row identity the
// export walk uses, so every emitted detail is the very row the list page
// selected even when several rows share the client correlation. Tool facts
// bind by invocation identity where the row carries one (0030); a legacy
// NULL-invocation row keeps the correlation-uniqueness guard (see
// loadRequestDetail).
func getRequestDetailOnKey(ctx context.Context, ex exportQueryRunner, orgID string, rowKey int64) (*RequestDetail, error) {
	if orgID == "" || rowKey <= 0 {
		return nil, ErrNotFound
	}
	return loadRequestDetail(ctx, ex, "org_id = $1::uuid AND id = $2::bigint", orgID, rowKey, true)
}

// loadRequestDetail runs the shared authorized projection under the caller's
// key predicate and applies the payload boundary decision. guardCorrelation
// (the exact-row path) additionally guards the LEGACY tool-child association:
// legacy child rows are keyed by (org_id, request_id) only — a correlation two
// legitimate invocations may share (0028) — so for a legacy row (no
// invocation identity) whose org holds more than one row carrying that
// correlation, child facts are not attributable to this physical row and NONE
// of them attach rather than silently attaching a sibling invocation's
// children to both rows. Invocation-bearing rows bind children exactly by
// invocation identity and need no guard.
func loadRequestDetail(ctx context.Context, ex exportQueryRunner, keyWhere, orgID string, key interface{}, guardCorrelation bool) (*RequestDetail, error) {
	access, _ := ctx.Value(requestPayloadAccessKey{}).(RequestPayloadAccess)
	payloadUserID := access.UserID
	human := access.SubjectType == "" || access.SubjectType == RequestPayloadHuman
	payloadDeny := access.DenyOwnHistory
	payloadOwner := access.UserID != "" && human
	// Delegated subject (N04-P05 T03): rows are pinned to the subject's own
	// attribution, and the payload columns additionally require the delegated
	// payload scope. An explicit deny still overrides the delegation.
	delegated, payloadGrantSQL := resolveDelegatedRowAccess(access)
	q := requestDetailRowSelect + keyWhere
	args := []interface{}{orgID, key, payloadUserID, payloadGrantSQL, payloadDeny, payloadOwner, access.Originals}
	if delegated {
		// Scope-pin the lookup to the delegated subject's own attribution: a
		// delegated agent/CI subject can never address another subject's row.
		args = append(args, access.AgentID)
		q += fmt.Sprintf(" AND agent_id::text = $%d", len(args))
	}
	var d RequestDetail
	var labelsRaw []byte
	var ownerID *string
	var invocationID *string
	err := ex.QueryRow(ctx, q, args...).Scan(
		&d.RequestID, &d.OrgID, &d.ModelRequested, &d.ModelUsed, &d.UpstreamURL,
		&d.Method, &d.StatusCode, &d.DurationMs, &d.TokensIn, &d.TokensOut,
		&d.Error, &d.CreatedAt, &d.PromptHash, &d.Response, &d.UpstreamRequest, &d.UpstreamResponse, &d.CacheHitType,
		&d.Counterfactual, &d.CostUSD, &d.ClassifierClass, &d.ClassifierConfidence,
		&d.ClassifierSource, &d.TierUsed, &d.ABGroup, &d.TaskID, &d.AgentID, &d.SessionID,
		&d.RoutingDecision, &d.HomeRegion, &d.FirstTokenMs, &d.AttemptCount, &d.RetryCount, &labelsRaw, &ownerID, &invocationID,
	)
	if err != nil {
		if IsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("request detail: %w", err)
	}
	d.Labels = decodeLabels(labelsRaw)
	// FIX-20: parse the stored response value into the view projection when
	// it is a v1 model-response envelope; legacy rows and denied/absent
	// values stay nil (the raw Response field is unchanged either way).
	d.ResponseView = ParseResponseEnvelope(d.Response)
	owned := ownerID != nil && payloadOwner && *ownerID == payloadUserID
	if requestDetailHidden(access, payloadDeny, payloadOwner, owned, delegated, payloadUserID, ownerID) {
		return nil, ErrNotFound
	}
	uniqueCarrier, err := uniqueCorrelationCarrier(ctx, ex, orgID, d.RequestID)
	if err != nil {
		return nil, err
	}
	return finalizeRequestDetail(ctx, ex, &d, orgID, payloadDeny, owned, payloadGrantSQL, invocationID, uniqueCarrier)
}

// uniqueCorrelationCarrier reports whether the org holds exactly one
// request_logs row carrying this correlation: the precondition for
// associating NULL-invocation tool facts (legacy rows, or facts a pre-0030
// writer mode emitted for a minted request) with that row. An empty/NULL
// correlation can never be unique-carrier (tool facts carry NOT NULL
// request_ids and cannot reference it at all).
func uniqueCorrelationCarrier(ctx context.Context, ex exportQueryRunner, orgID, requestID string) (bool, error) {
	if requestID == "" {
		return false, nil
	}
	var correlated int
	if err := ex.QueryRow(ctx,
		"SELECT COUNT(*) FROM request_logs WHERE org_id = $1::uuid AND request_id = $2",
		orgID, requestID).Scan(&correlated); err != nil {
		return false, fmt.Errorf("request detail correlation count: %w", err)
	}
	return correlated == 1, nil
}

// finalizeRequestDetail returns the finished detail: without payload
// authorization it returns metadata only — empty child lists, never related
// payload rows.
func finalizeRequestDetail(ctx context.Context, ex exportQueryRunner, d *RequestDetail, orgID string, payloadDeny, owned, payloadGrantSQL bool, invocationID *string, uniqueCarrier bool) (*RequestDetail, error) {
	if payloadDeny || (!owned && !payloadGrantSQL) {
		d.ToolCalls = []RequestToolCall{}
		d.ToolCallInvocations = []RequestToolCallInvocation{}
		return d, nil
	}
	return attachRequestChildren(ctx, ex, d, orgID, invocationID, uniqueCarrier)
}

// requestDetailHidden enforces the post-load visibility boundary: an explicit
// deny-own-history removes the caller's own resource entirely (metadata would
// still disclose that their history exists), and a caller holding neither
// ownership, delegation, grant nor org-wide metadata sees nothing at all —
// ErrNotFound both ways, so existence never leaks.
func requestDetailHidden(access RequestPayloadAccess, payloadDeny, payloadOwner, owned, delegated bool, payloadUserID string, ownerID *string) bool {
	if payloadDeny && payloadOwner && ownerID != nil && *ownerID == payloadUserID {
		return true
	}
	return !owned && !delegated && !access.Grant && !access.OrgWideMetadata
}

// attachRequestChildren loads the tool facts for d — the distinct tool names
// and the per-occurrence invocations — org-scoped exactly like the main row,
// sourced pre-truncation by loggerd. The bind predicate is the single
// association rule of this package (toolFactMatchesRow, 0030): invocation-
// bearing facts bind exactly to their own invocation ($3, NULL = never), and
// NULL-invocation facts (legacy, or pre-0030 writer mode) bind only when
// this row is the org's unique carrier of the correlation ($4). An empty
// result is a valid "none recorded" state; a transport/scan failure is
// surfaced, not swallowed.
func attachRequestChildren(ctx context.Context, ex exportQueryRunner, d *RequestDetail, orgID string, invocationID *string, uniqueCarrier bool) (*RequestDetail, error) {
	d.ToolCalls = []RequestToolCall{}
	tcRows, err := ex.Query(ctx, `
		SELECT tool_name FROM tool_calls
		WHERE org_id = $1::uuid AND request_id = $2
		  AND (invocation_id = $3::uuid OR (invocation_id IS NULL AND $4::boolean))
		ORDER BY id`, orgID, d.RequestID, invocationID, uniqueCarrier)
	if err != nil {
		return nil, fmt.Errorf("request detail tool calls: %w", err)
	}
	defer tcRows.Close()
	for tcRows.Next() {
		var name string
		if err := tcRows.Scan(&name); err != nil {
			return nil, fmt.Errorf("request detail tool calls scan: %w", err)
		}
		d.ToolCalls = append(d.ToolCalls, RequestToolCall{ToolName: name})
	}
	if err := tcRows.Err(); err != nil {
		return nil, fmt.Errorf("request detail tool calls rows: %w", err)
	}
	// Per-occurrence invocations with arguments (0014), same org scoping and
	// association rule as the distinct-name query above. Rows only exist for
	// post-0014 requests; empty = legacy/sample-only.
	d.ToolCallInvocations = []RequestToolCallInvocation{}
	invRows, err := ex.Query(ctx, `
		SELECT seq, call_id, tool_name, arguments FROM tool_call_invocations
		WHERE org_id = $1::uuid AND request_id = $2
		  AND (invocation_id = $3::uuid OR (invocation_id IS NULL AND $4::boolean))
		ORDER BY seq, id`, orgID, d.RequestID, invocationID, uniqueCarrier)
	if err != nil {
		return nil, fmt.Errorf("request detail tool call invocations: %w", err)
	}
	defer invRows.Close()
	for invRows.Next() {
		var inv RequestToolCallInvocation
		if err := invRows.Scan(&inv.Seq, &inv.CallID, &inv.ToolName, &inv.Arguments); err != nil {
			return nil, fmt.Errorf("request detail tool call invocations scan: %w", err)
		}
		d.ToolCallInvocations = append(d.ToolCallInvocations, inv)
	}
	if err := invRows.Err(); err != nil {
		return nil, fmt.Errorf("request detail tool call invocations rows: %w", err)
	}
	return d, nil
}
