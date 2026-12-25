package adminstore

import (
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

type dimensionalReportSum struct {
	quantity *big.Rat
	missing  bool
	estimate bool
}

func (s *dimensionalReportSum) add(o dimensionalReportObservation) error {
	if o.quantity == nil {
		s.missing = true
		return nil
	}
	q, err := dimensions.ParseDecimal(*o.quantity)
	if err != nil {
		return fmt.Errorf("read dimensional report quantity: %w", err)
	}
	if s.quantity == nil {
		s.quantity = new(big.Rat)
	}
	s.quantity.Add(s.quantity, reportRational(q))
	s.estimate = s.estimate || o.precision != dimensions.PrecisionExact
	return nil
}

func (s dimensionalReportSum) amount(unit string) (DimensionalReportAmount, error) {
	result := DimensionalReportAmount{Unit: unit, Coverage: dimensions.PrecisionUnknown}
	if s.quantity == nil {
		return result, nil
	}
	// Inputs are on the 18-place grid; formatting cannot round here.
	text := strings.TrimRight(strings.TrimRight(s.quantity.FloatString(18), "0"), ".")
	decimal, err := dimensions.ParseDecimal(text)
	if err != nil {
		return result, dimensionalReportConflict("report amount exceeds the decimal precision limit")
	}
	result.Quantity, result.Coverage = &decimal, dimensions.PrecisionExact
	if s.missing || s.estimate {
		result.Coverage = dimensions.PrecisionEstimated
	}
	return result, nil
}

type dimensionalReportAccumulator struct {
	q      DimensionalReportQuery
	groups map[string]dimensionalReportSum
	pool   dimensionalPoolAccumulator
}

func newDimensionalReportAccumulator(q DimensionalReportQuery) *dimensionalReportAccumulator {
	return &dimensionalReportAccumulator{q: q, groups: make(map[string]dimensionalReportSum),
		pool: dimensionalPoolAccumulator{shares: make(map[string]dimensionalReportSum)}}
}

func (a *dimensionalReportAccumulator) add(o dimensionalReportObservation) error {
	if o.ambiguousCorrection {
		return dimensionalReportConflict("an observation has unresolved, branched or overlong correction lineage")
	}
	if o.unit != a.q.Unit {
		return dimensionalReportConflict("pool contains observations in another unit")
	}
	if a.q.Pool != "" && o.source == a.q.Pool {
		if err := a.pool.add(o); err != nil {
			return err
		}
	}
	if o.boundary != dimensions.BoundaryMeasurement || (a.q.GroupKey != "" && a.q.GroupKey != o.group) {
		return nil
	}
	return addDimensionalReportGroup(a.groups, o.group, o)
}

func addDimensionalReportGroup(groups map[string]dimensionalReportSum, key string, o dimensionalReportObservation) error {
	sum := groups[key]
	if err := sum.add(o); err != nil {
		return err
	}
	groups[key] = sum
	return nil
}

func (a *dimensionalReportAccumulator) finish(result *DimensionalReport) error {
	a.addEmptyCells()
	keys := dimensionalReportKeys(a.groups)
	groups, err := dimensionalReportGroups(a.groups, keys, a.q.Unit)
	if err != nil {
		return err
	}
	result.TotalGroups = len(groups)
	offset := min(NewPageFilter(a.q.Page, a.q.PageSize).Offset(), len(groups))
	end := min(offset+a.q.PageSize, len(groups))
	result.Groups = groups[offset:end]
	if a.q.Pool == "" {
		return nil
	}
	pool, err := a.pool.finish(a.q.Unit)
	result.Allocation = &pool
	return err
}

func (a *dimensionalReportAccumulator) addEmptyCells() {
	switch a.q.Slice {
	case DimensionalByDay:
		year, month, day := a.q.From.UTC().Date()
		for t := time.Date(year, month, day, 0, 0, 0, 0, time.UTC); t.Before(a.q.To); t = t.AddDate(0, 0, 1) {
			key := dimensionalReportDay(t)
			if _, ok := a.groups[key]; !ok {
				a.groups[key] = dimensionalReportSum{}
			}
		}
	case DimensionalByMeter:
		if _, ok := a.groups[a.q.Meter]; !ok {
			a.groups[a.q.Meter] = dimensionalReportSum{}
		}
	default:
		if len(a.groups) == 0 {
			a.groups[a.q.GroupKey] = dimensionalReportSum{}
		}
	}
}

func dimensionalReportDay(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func dimensionalReportKeys(groups map[string]dimensionalReportSum) []string {
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func dimensionalReportGroups(groups map[string]dimensionalReportSum, keys []string, unit string) ([]DimensionalReportGroup, error) {
	out := make([]DimensionalReportGroup, 0, len(keys))
	for _, key := range keys {
		amount, err := groups[key].amount(unit)
		if err != nil {
			return nil, err
		}
		row := DimensionalReportGroup{DimensionalReportAmount: amount}
		if key != "" {
			row.Key = &key
		}
		out = append(out, row)
	}
	return out, nil
}

type dimensionalPoolAccumulator struct {
	measured bool
	total    dimensionalReportSum
	shares   map[string]dimensionalReportSum
}

func (p *dimensionalPoolAccumulator) add(o dimensionalReportObservation) error {
	if o.boundary == dimensions.BoundaryMeasurement {
		if p.measured {
			return dimensionalReportConflict("pool must have at most one measurement in the window")
		}
		p.measured = true
		return p.total.add(o)
	}
	if err := addDimensionalReportGroup(p.shares, o.request, o); err != nil {
		return err
	}
	if len(p.shares) > maxDimensionalPoolShares {
		return dimensionalReportConflict("pool has more than 100 share groups")
	}
	return nil
}

func (p dimensionalPoolAccumulator) finish(unit string) (DimensionalReportPool, error) {
	var result DimensionalReportPool
	var err error
	if result.Total, err = p.total.amount(unit); err != nil {
		return result, err
	}
	if result.Shares, err = dimensionalReportGroups(p.shares, dimensionalReportKeys(p.shares), unit); err != nil {
		return result, err
	}
	remainder, err := p.remainder()
	if err != nil {
		return result, err
	}
	result.Unallocated, err = remainder.amount(unit)
	return result, err
}

func (p dimensionalPoolAccumulator) remainder() (dimensionalReportSum, error) {
	if p.total.quantity == nil {
		return dimensionalReportSum{}, nil
	}
	var allocated big.Rat
	missing, estimated := false, p.total.estimate
	for _, share := range p.shares {
		missing = missing || share.missing
		estimated = estimated || share.estimate
		if share.quantity != nil {
			allocated.Add(&allocated, share.quantity)
		}
	}
	remaining := new(big.Rat).Sub(p.total.quantity, &allocated)
	if remaining.Sign() < 0 {
		return dimensionalReportSum{}, dimensionalReportConflict("known shares exceed the pool total")
	}
	if missing {
		return dimensionalReportSum{}, nil
	}
	return dimensionalReportSum{quantity: remaining, estimate: estimated}, nil
}

func reportRational(d dimensions.Decimal) *big.Rat {
	rational, _ := new(big.Rat).SetString(d.String())
	return rational
}
