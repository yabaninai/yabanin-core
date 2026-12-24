package adminstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// DimensionalReportVersion identifies the fixed request/window definition.
const DimensionalReportVersion = 1

// ErrInvalidDimensionalReport indicates an invalid client-supplied definition.
var ErrInvalidDimensionalReport = errors.New("invalid dimensional report")

// ErrInvalidStoredDimensionalReport indicates a preset that must be replaced before it can run.
var ErrInvalidStoredDimensionalReport = errors.New("saved report definition is invalid; save a replacement")

// DimensionalReportPreset is one private, fixed-window report definition per org and caller.
type DimensionalReportPreset struct {
	RequestID string `json:"request_id"`
	From      string `json:"from"`
	To        string `json:"to"`
}

func (r DimensionalReportPreset) componentQuery(org string, page int) (DimensionalComponentQuery, error) {
	if dimensions.ValidateIdentifier("request_id", r.RequestID) != nil {
		return DimensionalComponentQuery{}, fmt.Errorf("invalid report request_id")
	}
	from, err := reportBound("from", r.From)
	if err != nil {
		return DimensionalComponentQuery{}, err
	}
	to, err := reportBound("to", r.To)
	if err != nil {
		return DimensionalComponentQuery{}, err
	}
	if span := to.Sub(from); span <= 0 || span > 31*24*time.Hour {
		return DimensionalComponentQuery{}, fmt.Errorf("report window must be positive and at most 31 days")
	}
	return DimensionalComponentQuery{
		TenantID: org, RequestID: r.RequestID, From: from, To: to, PageFilter: NewPageFilter(page, DefaultPageSize),
	}, nil
}

func reportBound(name, value string) (time.Time, error) {
	if err := dimensions.ValidateWireInstant(name, value); err != nil {
		return time.Time{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || t.IsZero() || !dimensions.JSONRepresentableInstant(t.UTC()) {
		return time.Time{}, fmt.Errorf("invalid report %s instant", name)
	}
	return t.UTC(), nil
}

// CanonicalDimensionalReport validates a definition and preserves its exact instants in UTC.
func CanonicalDimensionalReport(report DimensionalReportPreset) (DimensionalReportPreset, error) {
	query, err := report.componentQuery("", 1)
	if err != nil {
		return DimensionalReportPreset{}, err
	}
	return DimensionalReportPreset{RequestID: query.RequestID, From: query.From.Format(time.RFC3339Nano), To: query.To.Format(time.RFC3339Nano)}, nil
}

// SaveDimensionalReport replaces the caller's definition without changing any observations.
func (s *Store) SaveDimensionalReport(ctx context.Context, org, owner string, report DimensionalReportPreset) error {
	report, err := CanonicalDimensionalReport(report)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidDimensionalReport, err)
	}
	return s.withOrgReadSnapshot(ctx, org, func(tx auditTx) error {
		if err := authorizeDimensionalReport(ctx, tx, org, owner); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO dimensional_reports (org_id, owner_id, definition_version, request_id, window_from, window_to)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6)
			ON CONFLICT (org_id, owner_id) DO UPDATE
			SET definition_version = EXCLUDED.definition_version, request_id = EXCLUDED.request_id,
			    window_from = EXCLUDED.window_from, window_to = EXCLUDED.window_to`,
			org, owner, DimensionalReportVersion, report.RequestID, report.From, report.To)
		if err != nil {
			return fmt.Errorf("save dimensional report: %w", err)
		}
		return nil
	})
}

// RunDimensionalReport checks current account and grants in the same snapshot as the definition and result.
func (s *Store) RunDimensionalReport(ctx context.Context, org, owner string, page int) ([]dimensions.Component, int64, DimensionalComponentQuery, error) {
	var rows []dimensions.Component
	var total int64
	var query DimensionalComponentQuery
	err := s.withOrgReadSnapshot(ctx, org, func(tx auditTx) error {
		if err := authorizeDimensionalReport(ctx, tx, org, owner); err != nil {
			return err
		}
		var err error
		query, err = loadDimensionalReportQuery(ctx, tx, org, owner, page)
		if err != nil {
			return err
		}
		rows, total, err = queryDimensionalPage(ctx, tx, org, query)
		return err
	})
	if err != nil {
		return nil, 0, DimensionalComponentQuery{}, err
	}
	return rows, total, query, nil
}

func authorizeDimensionalReport(ctx context.Context, tx auditTx, org, owner string) error {
	var root bool
	var role string
	err := tx.QueryRow(ctx, `SELECT u.is_root, COALESCE(m.role, '')
		FROM admin_users u LEFT JOIN admin_org_memberships m ON m.user_id = u.id AND m.org_id = $1::uuid
		WHERE u.id = $2::uuid AND u.active`, org, owner).Scan(&root, &role)
	if err != nil {
		return fmt.Errorf("read dimensional preset access: %w", err)
	}
	if !root && !RoleHas(role, PermAnalyticsRead) {
		return ErrNotFound
	}
	return nil
}

func loadDimensionalReportQuery(ctx context.Context, tx auditTx, org, owner string, page int) (DimensionalComponentQuery, error) {
	var report DimensionalReportPreset
	var version int
	err := tx.QueryRow(ctx, `SELECT definition_version, request_id, window_from, window_to FROM dimensional_reports
			WHERE org_id = $1::uuid AND owner_id = $2::uuid`, org, owner).
		Scan(&version, &report.RequestID, &report.From, &report.To)
	if err != nil {
		return DimensionalComponentQuery{}, err
	}
	if version != DimensionalReportVersion {
		return DimensionalComponentQuery{}, ErrInvalidStoredDimensionalReport
	}
	query, err := report.componentQuery(org, page)
	if err != nil {
		return DimensionalComponentQuery{}, ErrInvalidStoredDimensionalReport
	}
	return query, nil
}
