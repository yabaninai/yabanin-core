package adminstore

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// DimensionalSlice selects one grouping axis inside an org, tenant, meter and unit.
type DimensionalSlice string

// Report grouping axes use an explicit vocabulary rather than arbitrary columns.
const (
	DimensionalByRequest  DimensionalSlice = "request"
	DimensionalByModel    DimensionalSlice = "model"
	DimensionalByProvider DimensionalSlice = "provider"
	DimensionalByDay      DimensionalSlice = "day"
	DimensionalByMeter    DimensionalSlice = "meter"
)

const (
	maxDimensionalReportPage = 1_000_000
	maxDimensionalReportRows = 10_000
	maxDimensionalPoolShares = 100
	maxDimensionalLineage    = 64
)

// DimensionalReportQuery describes a bounded, half-open event-time window.
// GroupKey selects a named cell even if it has no observations. Pool selects
// a source_ref for reconciliation independently of grouping and pagination.
type DimensionalReportQuery struct {
	TenantID string           `json:"tenant_id"`
	Meter    string           `json:"meter"`
	Unit     string           `json:"unit"`
	Slice    DimensionalSlice `json:"slice"`
	GroupKey string           `json:"group_key,omitempty"`
	Pool     string           `json:"pool,omitempty"`
	From     time.Time        `json:"from"`
	To       time.Time        `json:"to"`
	Page     int              `json:"page"`
	PageSize int              `json:"page_size"`
}

// Validate rejects unbounded reads and invalid slice keys before accessing storage.
func (q DimensionalReportQuery) Validate() error {
	for _, field := range []struct{ name, value string }{
		{"tenant_id", q.TenantID}, {"meter", q.Meter}, {"unit", q.Unit},
	} {
		if err := dimensions.ValidateIdentifier(field.name, field.value); err != nil {
			return err
		}
	}
	if !q.From.Before(q.To) || q.To.Sub(q.From) > 31*24*time.Hour {
		return errors.New("from and to must define a non-empty window of at most 31 days")
	}
	if !validReportInstant(q.From) || !validReportInstant(q.To) {
		return errors.New("from and to must be RFC3339-compatible instants")
	}
	if strings.Contains(q.Unit, ",") {
		return errors.New("exactly one unit is required; unit lists are not supported")
	}
	return q.validatePageAndSlice()
}

func (q DimensionalReportQuery) validatePageAndSlice() error {
	if q.Page < 0 || q.Page > maxDimensionalReportPage || q.PageSize < 0 || q.PageSize > MaxPageSize {
		return errors.New("page or page_size is out of range")
	}
	return q.validateSlice()
}

func validReportInstant(t time.Time) bool {
	return !t.IsZero() && dimensions.JSONRepresentableInstant(t.UTC())
}

func (q DimensionalReportQuery) validateSlice() error {
	switch q.Slice {
	case DimensionalByRequest, DimensionalByModel, DimensionalByProvider:
	case DimensionalByDay, DimensionalByMeter:
		if q.GroupKey != "" {
			return errors.New("group_key is only supported for request, model and provider")
		}
	default:
		return errors.New("slice must be request, model, provider, day or meter")
	}
	for _, field := range []struct{ name, value string }{{"group_key", q.GroupKey}, {"pool", q.Pool}} {
		if field.value == "" {
			continue
		}
		if err := dimensions.ValidateIdentifier(field.name, field.value); err != nil {
			return err
		}
	}
	return nil
}

// DimensionalReportAmount distinguishes absent measurements from explicit zero.
// Estimated includes a known subtotal with some unquantified observations.
type DimensionalReportAmount struct {
	Quantity *dimensions.Decimal  `json:"quantity"`
	Unit     string               `json:"unit"`
	Coverage dimensions.Precision `json:"coverage"`
}

// DimensionalReportGroup is one cell. A null key means missing attribution.
type DimensionalReportGroup struct {
	Key *string `json:"key"`
	DimensionalReportAmount
}

// DimensionalReportPool reconciles one declared source_ref. Its shares are
// grouped by request, and a missing remainder cannot be interpreted as zero.
type DimensionalReportPool struct {
	Total       DimensionalReportAmount  `json:"total"`
	Shares      []DimensionalReportGroup `json:"shares"`
	Unallocated DimensionalReportAmount  `json:"unallocated"`
}

// DimensionalReport is a page of cells with the exact applied scope.
type DimensionalReport struct {
	OrgID string `json:"org_id"`
	DimensionalReportQuery
	TotalGroups      int                         `json:"total_groups"`
	Groups           []DimensionalReportGroup    `json:"groups"`
	Allocation       *DimensionalReportPool      `json:"allocation,omitempty"`
	AttributionBasis DimensionalAttributionBasis `json:"attribution_basis,omitempty"`
}

// DimensionalAttributionBasis describes how history was matched, not whether it resolved.
type DimensionalAttributionBasis string

// DimensionalVisibleHistoryCorrelation does not prove invocation identity.
const DimensionalVisibleHistoryCorrelation DimensionalAttributionBasis = "visible_history_correlation"

// ErrDimensionalReportConflict indicates that the selected observations
// cannot produce a bounded, single-unit reconciled report.
var ErrDimensionalReportConflict = errors.New("dimensional report cannot reconcile selected observations")

func dimensionalReportConflict(reason string) error {
	return fmt.Errorf("%w: %s", ErrDimensionalReportConflict, reason)
}
