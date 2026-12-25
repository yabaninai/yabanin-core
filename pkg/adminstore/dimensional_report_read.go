package adminstore

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

type dimensionalReportObservation struct {
	request, group, unit, source string
	boundary                     dimensions.Boundary
	precision                    dimensions.Precision
	quantity                     *string
	eventSecond                  string
	ambiguousCorrection          bool
}

// A refused window feeds zero rows to measurement, lineage and attribution
// work. The window bounds compare the int64 whole-second carrier
// event_time_unix_i: under row-level security only leakproof operators
// promote into index quals (restriction_is_securely_promotable) and the
// numeric operators are not leakproof, so the numeric second carrier would
// demote every window bound to a filter and force a whole-prefix scan. The
// int8/int4 row comparison is leakproof, seeks the window index, and orders
// it exactly.
const dimensionalReportSQL = `WITH bounded AS MATERIALIZED (
  SELECT d.org_id, d.tenant_id, d.request_id, d.event_id, d.component_id, d.meter,
         d.unit, d.source_ref, d.boundary, d.precision_kind, d.quantity_text,
         d.event_time_unix, d.lifecycle, d.corrects_event_id, d.corrects_component_id
  FROM dimensional_components d
  WHERE d.org_id = $1::uuid AND d.tenant_id = $2 AND d.meter = $3
    AND (d.event_time_unix_i, d.event_time_nanos) >= ($5::bigint, $6::int)
    AND (d.event_time_unix_i, d.event_time_nanos) < ($7::bigint, $8::int)
  ORDER BY d.event_time_unix_i, d.event_time_nanos
  LIMIT $11::int
), cap AS (SELECT count(*) >= $11 AS exceeded FROM bounded),
eligible AS MATERIALIZED (
  SELECT raw.org_id, raw.tenant_id, raw.request_id, raw.event_id, raw.component_id, raw.meter,
         raw.unit, raw.source_ref, raw.boundary, raw.precision_kind, raw.quantity_text,
         raw.event_time_unix, raw.lifecycle, raw.corrects_event_id, raw.corrects_component_id
  FROM bounded raw
  LIMIT (SELECT CASE WHEN exceeded THEN 0 ELSE $11::int END FROM cap)
)
SELECT '', '', '', '', '', NULL::text, '', '', false, true FROM cap WHERE exceeded
UNION ALL
SELECT d.request_id, d.unit, d.source_ref, d.boundary, d.precision_kind, d.quantity_text,
  CASE $10::text
    WHEN 'request' THEN d.request_id
    WHEN 'meter' THEN d.meter
    WHEN 'model' THEN COALESCE(history.model, '')
    WHEN 'provider' THEN COALESCE(attempts.provider, '')
    ELSE ''
  END,
  d.event_time_unix::text, lineage.ambiguous, false
FROM eligible d
LEFT JOIN LATERAL (
  SELECT true AS found FROM dimensional_components c
  WHERE c.org_id = d.org_id AND c.tenant_id = d.tenant_id
    AND c.corrects_event_id IS NOT NULL
    AND c.corrects_event_id = d.event_id AND c.corrects_component_id = d.component_id
  LIMIT 1
) successor ON true
LEFT JOIN LATERAL (
  SELECT d.lifecycle = 'corrected' AND EXISTS (
    WITH RECURSIVE ancestors(event_id, component_id, predecessor_event, predecessor_component, depth) AS (
      SELECT d.event_id, d.component_id, d.corrects_event_id, d.corrects_component_id, 1
      UNION ALL
      SELECT p.event_id, p.component_id, p.corrects_event_id, p.corrects_component_id, a.depth + 1
      FROM ancestors a JOIN dimensional_components p ON
        p.org_id = d.org_id AND p.tenant_id = d.tenant_id AND p.lifecycle = 'corrected'
        AND p.event_id = a.predecessor_event AND p.component_id = a.predecessor_component
      WHERE a.depth <= $12::int
    )
    SELECT FROM ancestors a
    WHERE a.depth > $12::int OR a.predecessor_event IS NULL OR EXISTS (
      SELECT FROM dimensional_components sibling
      WHERE sibling.org_id = d.org_id AND sibling.tenant_id = d.tenant_id
        AND sibling.corrects_event_id IS NOT NULL
        AND sibling.corrects_event_id = a.predecessor_event
        AND sibling.corrects_component_id = a.predecessor_component
        AND (sibling.event_id, sibling.component_id) <> (a.event_id, a.component_id)
    )
  ) AS ambiguous
) lineage ON true
LEFT JOIN LATERAL (
  SELECT min(l.id) AS id, min(l.model_used) AS model
  FROM (
    SELECT id, model_used FROM request_logs
    WHERE $10 IN ('model', 'provider') AND $2 = $1::uuid::text
      AND org_id = d.org_id AND request_id IS NOT NULL AND request_id = d.request_id AND COALESCE(ab_group, '') <> 'shadow'
    LIMIT 2
  ) l
  HAVING count(*) = 1
) history ON true
LEFT JOIN LATERAL (
  SELECT min(a.provider) AS provider
  FROM request_attempt_sets s
  JOIN request_attempts a ON a.org_id = s.org_id AND a.invocation_id = s.invocation_id
  WHERE $10 = 'provider' AND s.org_id = d.org_id AND s.row_key = history.id
    AND s.schema_version = 1 AND s.coverage = 'complete' AND a.outcome <> 'not_executed'
  HAVING bool_and(a.outcome = 'executed') AND min(a.provider) = max(a.provider)
) attempts ON true
WHERE successor.found IS NULL
  AND (d.boundary = 'measurement' AND d.unit = $4 OR ($9 <> '' AND d.source_ref = $9))`

// QueryDimensionalReport reads a single, bounded snapshot of one tenant's observations.
func (s *Store) QueryDimensionalReport(ctx context.Context, orgID string, q DimensionalReportQuery) (DimensionalReport, error) {
	if err := q.Validate(); err != nil {
		return DimensionalReport{}, err
	}
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return DimensionalReport{}, err
	}
	page := NewPageFilter(q.Page, q.PageSize)
	q.Page, q.PageSize = page.Page, page.PageSize
	q.From, q.To = q.From.UTC(), q.To.UTC()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result := DimensionalReport{OrgID: org, DimensionalReportQuery: q}
	if q.Slice == DimensionalByModel || q.Slice == DimensionalByProvider {
		result.AttributionBasis = DimensionalVisibleHistoryCorrelation
	}
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		return readDimensionalReport(ctx, tx, org, q, &result)
	})
	if err != nil {
		return DimensionalReport{}, err
	}
	return result, nil
}

func readDimensionalReport(ctx context.Context, tx auditTx, org string, q DimensionalReportQuery, result *DimensionalReport) error {
	args, err := dimensionalReportArgs(org, q)
	if err != nil {
		return fmt.Errorf("bind dimensional report window: %w", err)
	}
	rows, err := tx.Query(ctx, dimensionalReportSQL, args...)
	if err != nil {
		return fmt.Errorf("read dimensional report: %w", err)
	}
	defer rows.Close()
	aggregate := newDimensionalReportAccumulator(q)
	for rows.Next() {
		var o dimensionalReportObservation
		var exceeded bool
		if err := rows.Scan(&o.request, &o.unit, &o.source, &o.boundary, &o.precision, &o.quantity, &o.group, &o.eventSecond, &o.ambiguousCorrection, &exceeded); err != nil {
			return fmt.Errorf("scan dimensional report observation: %w", err)
		}
		if exceeded {
			return dimensionalReportConflict("more than 10000 observations in the meter window; narrow the window")
		}
		if q.Slice == DimensionalByDay {
			if err := o.setDay(); err != nil {
				return err
			}
		}
		if err := aggregate.add(o); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate dimensional report observations: %w", err)
	}
	return aggregate.finish(result)
}

// dimensionalReportArgs binds the report query. The window seconds bind as
// int64 so the bounds compare with the leakproof int8 operators: under
// row-level security only leakproof quals promote into index quals, and the
// numeric operators are not leakproof. The seconds carrier is the true
// mathematical second; instants below the int64 second floor (where
// time.Time.Unix wraps) have no int64 bound and are refused — their stored
// rows carry a NULL event_time_unix_i and no int64-bounded window can
// address them.
func dimensionalReportArgs(org string, q DimensionalReportQuery) ([]any, error) {
	fromSec, err := dimensionalWindowSeconds(q.From)
	if err != nil {
		return nil, err
	}
	toSec, err := dimensionalWindowSeconds(q.To)
	if err != nil {
		return nil, err
	}
	args := []any{org, q.TenantID, q.Meter, q.Unit, fromSec, dimensionalFractionNanos(q.From),
		toSec, dimensionalFractionNanos(q.To)}
	return append(args, q.Pool, string(q.Slice), maxDimensionalReportRows+1, maxDimensionalLineage), nil
}

// dimensionalWindowSeconds returns the instant's exact floored second as the
// int64 window carrier. time.Time.Unix is exact for every instant at or above
// dimensionalSecondFloor; below it the Unix second wraps mod 2^64 and the true
// second no longer fits int64.
func dimensionalWindowSeconds(t time.Time) (int64, error) {
	if t.Before(dimensionalSecondFloor) {
		return 0, fmt.Errorf("instant %s is below the int64 window-second floor", t)
	}
	return t.Unix(), nil
}

func (o *dimensionalReportObservation) setDay() error {
	second, err := strconv.ParseInt(o.eventSecond, 10, 64)
	if err != nil {
		return fmt.Errorf("read dimensional report day: %w", err)
	}
	o.group = dimensionalReportDay(time.Unix(second, 0))
	return nil
}
