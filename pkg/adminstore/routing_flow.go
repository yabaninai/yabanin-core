package adminstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

const (
	// RoutingFlowDefaultLimit and RoutingFlowMaxLimit bound aggregate rows per page.
	RoutingFlowDefaultLimit = 50
	// RoutingFlowMaxLimit bounds the transition rows one flow page may return.
	RoutingFlowMaxLimit = 200
	// RoutingFlowMaxWindow is the widest half-open window one flow read accepts.
	RoutingFlowMaxWindow = 90 * 24 * time.Hour
	routingFlowTimeout   = 5 * time.Second
)

// RoutingFlowQuery selects one organization's recorded terminal transitions.
type RoutingFlowQuery struct {
	OrgID          string    `json:"org_id"`
	From           time.Time `json:"from"`
	To             time.Time `json:"to"`
	Route          string    `json:"route,omitempty"`
	AgentID        string    `json:"agent_id,omitempty"`
	RequestedModel string    `json:"model_requested,omitempty"`
	UsedModel      string    `json:"model_used,omitempty"`
	Limit          int       `json:"limit"`
	Offset         int64     `json:"offset"`
}

// Validate checks scope and work bounds before the store issues SQL.
func (q RoutingFlowQuery) Validate() error {
	if !canonicalRoutingFlowUUID(q.OrgID) {
		return errors.New("org_id must be a canonical UUID")
	}
	if !q.validWindow() {
		return errors.New("an ordered from/to window of at most 90 days is required")
	}
	if q.Limit < 1 || q.Limit > RoutingFlowMaxLimit || q.Offset < 0 {
		return errors.New("limit must be between 1 and 200 and offset must be nonnegative")
	}
	if q.AgentID != "" && !canonicalRoutingFlowUUID(q.AgentID) {
		return errors.New("agent_id must be a canonical UUID")
	}
	return nil
}

func (q RoutingFlowQuery) validWindow() bool {
	span := q.To.Sub(q.From)
	return !q.From.IsZero() && !q.To.IsZero() && span >= 0 && span <= RoutingFlowMaxWindow
}

func canonicalRoutingFlowUUID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id.String() == raw
}

// RoutingFlowCounts partitions persisted non-shadow terminal rows by client attribution.
type RoutingFlowCounts struct {
	TerminalRows     int64 `json:"terminal_rows"`
	AttributedRows   int64 `json:"attributed_rows"`
	UnattributedRows int64 `json:"unattributed_rows"`
}

// RoutingFlowRow groups identical recorded dimensions and attribution, not attempts.
type RoutingFlowRow struct {
	AgentID        *string `json:"agent_id"`
	Route          *string `json:"route"`
	RequestedModel *string `json:"model_requested"`
	UsedModel      *string `json:"model_used"`
	Provider       *string `json:"provider"`
	Attribution    string  `json:"attribution"`
	RoutingFlowCounts
}

// RoutingFlowCoverage describes attribution across the full filtered window, not a page.
type RoutingFlowCoverage struct {
	RoutingFlowCounts
	AttributionShare *float64 `json:"attribution_share"`
	ClientCallsExact bool     `json:"client_calls_exact"`
	ProviderIdentity string   `json:"provider_identity"`
}

// RoutingFlowPage returns one page with the effective selection and unpaged coverage.
type RoutingFlowPage struct {
	RoutingFlowQuery
	Rows       []RoutingFlowRow    `json:"rows"`
	Coverage   RoutingFlowCoverage `json:"coverage"`
	NextOffset *int64              `json:"next_offset"`
}

func shapeRoutingFlowPage(q RoutingFlowQuery, rows []RoutingFlowRow, counts RoutingFlowCounts) *RoutingFlowPage {
	page := &RoutingFlowPage{
		RoutingFlowQuery: q,
		Rows:             rows,
		Coverage:         RoutingFlowCoverage{RoutingFlowCounts: counts, ProviderIdentity: "not_recorded"},
	}
	if rows == nil {
		page.Rows = []RoutingFlowRow{}
	}
	if len(rows) > q.Limit {
		page.Rows = rows[:q.Limit]
		next := q.Offset + int64(q.Limit)
		page.NextOffset = &next
	}
	if counts.TerminalRows > 0 {
		share := safeRate(counts.AttributedRows, counts.TerminalRows)
		page.Coverage.AttributionShare = &share
	}
	return page
}

// GetRoutingFlow reads a bounded page and its unpaged coverage from one statement snapshot.
func (s *Store) GetRoutingFlow(ctx context.Context, q RoutingFlowQuery) (*RoutingFlowPage, error) {
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if s.db == nil {
		return nil, errors.New("database not available")
	}
	q.From, q.To = dbTimeGrid(q.From.UTC()), dbTimeGrid(q.To.UTC())
	ctx, cancel := context.WithTimeout(ctx, routingFlowTimeout)
	defer cancel()
	rows, err := s.db.Query(ctx, routingFlowSQL,
		q.OrgID, q.From, q.To, q.Route, q.AgentID, q.RequestedModel, q.UsedModel, q.Limit+1, q.Offset)
	if err != nil {
		return nil, fmt.Errorf("read routing flow: %w", err)
	}
	defer rows.Close()
	var counts RoutingFlowCounts
	var records []RoutingFlowRow
	for rows.Next() {
		var row RoutingFlowRow
		var attribution *string
		if err := rows.Scan(&counts.TerminalRows, &counts.AttributedRows, &counts.UnattributedRows,
			&row.AgentID, &row.Route, &row.RequestedModel, &row.UsedModel, &attribution,
			&row.TerminalRows, &row.AttributedRows, &row.UnattributedRows); err != nil {
			return nil, fmt.Errorf("scan routing flow: %w", err)
		}
		// The coverage row survives even when the requested page has no groups.
		if attribution != nil {
			row.Attribution = *attribution
			records = append(records, row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read routing flow: %w", err)
	}
	return shapeRoutingFlowPage(q, records, counts), nil
}

// Admissions and completed/failed facts distinguish client terminals from other rows
// without using correlation IDs, counters or mutable model configuration.
const routingFlowSQL = `
WITH classified AS (
    SELECT rl.agent_id, NULLIF(rl.endpoint, '') AS route,
           NULLIF(rl.model_requested, '') AS requested, NULLIF(rl.model_used, '') AS used,
           CASE
             WHEN a.kind = 'judge' THEN 'judge'
             WHEN a.kind = 'shadow' THEN 'shadow_invocation'
             WHEN rl.cache_hit_type IN ('exact', 'pg_exact', 'semantic') AND rl.cost_status = 'cache_hit' THEN 'cache'
             WHEN a.state = 'reconciled' AND a.kind IN ('chat', 'stream')
               AND f.event->>'event_type' IN ('request.completed', 'request.failed')
               AND a.resolved_at IS NOT NULL THEN
                 CASE WHEN a.resolved_at >= $3 THEN 'late' ELSE 'client_terminal' END
             WHEN rl.model_used = '' THEN 'terminal_unknown'
             ELSE 'unlinked'
           END AS attribution
    FROM request_logs rl
    LEFT JOIN request_admissions a ON a.invocation_id = rl.invocation_id AND a.org_id = rl.org_id::text
    LEFT JOIN request_terminal_facts f ON f.invocation_id = a.invocation_id AND f.org_id = a.org_id AND f.kind = a.kind
    WHERE rl.org_id = $1::uuid AND rl.created_at >= $2 AND rl.created_at < $3
      AND rl.ab_group IS DISTINCT FROM 'shadow'
      AND ($4::text = '' OR rl.endpoint = $4::text)
      AND ($5::text = '' OR rl.agent_id = NULLIF($5::text, '')::uuid)
      AND ($6::text = '' OR rl.model_requested = $6::text)
      AND ($7::text = '' OR rl.model_used = $7::text)
), grouped AS (
    SELECT agent_id, route, requested, used, attribution,
           COUNT(*) AS terminal_rows,
           COUNT(*) FILTER (WHERE attribution = 'client_terminal') AS attributed_rows,
           COUNT(*) FILTER (WHERE attribution <> 'client_terminal') AS unattributed_rows
    FROM classified
    GROUP BY agent_id, route, requested, used, attribution
), coverage AS (
    SELECT COALESCE(SUM(terminal_rows), 0)::bigint AS terminal_rows,
           COALESCE(SUM(attributed_rows), 0)::bigint AS attributed_rows,
           COALESCE(SUM(unattributed_rows), 0)::bigint AS unattributed_rows
    FROM grouped
), page AS (
    SELECT * FROM grouped
    ORDER BY terminal_rows DESC, agent_id, route, requested, used, attribution
    LIMIT $8::bigint OFFSET $9::bigint
)
SELECT c.terminal_rows, c.attributed_rows, c.unattributed_rows,
       p.agent_id::text, p.route, p.requested, p.used, p.attribution,
       COALESCE(p.terminal_rows, 0), COALESCE(p.attributed_rows, 0), COALESCE(p.unattributed_rows, 0)
FROM coverage c LEFT JOIN page p ON true
ORDER BY p.terminal_rows DESC, p.agent_id, p.route, p.requested, p.used, p.attribution`
