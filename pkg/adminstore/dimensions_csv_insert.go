package adminstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

const dimensionalCSVIdentityIndex = "ux_dimensional_components_csv_identity"

const dimensionalCSVInsertSQL = `INSERT INTO public.dimensional_components (
	org_id, tenant_id, event_id, component_id, request_id, task_id,
	meter, unit, quantity_text, bounds_lower_text, bounds_upper_text,
	source_kind, source_ref, method, formula, factor_version,
	event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
	boundary, allocation_basis,
	precision_kind, lifecycle, corrects_component_id, coverage_meters, csv_external_id
) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
	$15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27)`

// DimensionalCSVIdentityConflictError identifies only collisions on the
// migration 0038 CSV identity index; primary-key collisions remain raw errors.
type DimensionalCSVIdentityConflictError struct {
	TenantID   string
	Meter      string
	SourceKind string
	SourceRef  string
	ExternalID string
}

func (e *DimensionalCSVIdentityConflictError) Error() string {
	return "dimensional CSV identity conflict"
}

func insertCSVDimensionalComponent(ctx context.Context, tx auditTx, orgID string, component dimensions.Component, externalID string) error {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return fmt.Errorf("invalid dimensional CSV organization: %w", err)
	}
	if tx == nil {
		return errors.New("dimensional CSV transaction is required")
	}
	if err := component.Validate(); err != nil {
		return fmt.Errorf("invalid dimensional CSV component: %w", err)
	}
	if err := refuseMethodProvenance(component); err != nil {
		return fmt.Errorf("invalid dimensional CSV component: %w", err)
	}
	if err := dimensions.ValidateIdentifier("csv_external_id", externalID); err != nil {
		return fmt.Errorf("invalid dimensional CSV external id: %w", err)
	}
	args := dimensionalInsertArgs(org, dimensionalCarrierFromComponent(component))
	args = append(args, externalID)
	tag, err := tx.Exec(ctx, dimensionalCSVInsertSQL, args...)
	if err != nil {
		if isDimensionalCSVIdentityConflict(err) {
			return &DimensionalCSVIdentityConflictError{
				TenantID: component.TenantID, Meter: component.Meter,
				SourceKind: component.SourceKind, SourceRef: component.SourceRef,
				ExternalID: externalID,
			}
		}
		return fmt.Errorf("insert dimensional CSV component: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("insert dimensional CSV component: expected one row inserted, got %d", tag.RowsAffected())
	}
	return nil
}

func isDimensionalCSVIdentityConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" &&
		pgErr.SchemaName == "public" && pgErr.TableName == "dimensional_components" &&
		pgErr.ConstraintName == dimensionalCSVIdentityIndex
}
