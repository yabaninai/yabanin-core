package carbon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// Report echoes date labels without filtering the in-memory totals by date.
func (p *Pack) Report(_ context.Context, orgID, from, until, _ string) ([]byte, error) {
	if err := p.readyErr(); err != nil {
		return nil, err
	}
	// The Go library report permits its profile's aggregate selectors; it is not a tenant API.
	data, err := p.program.Report(orgID, from, until, profile.ReportOptions{AllowAggregate: true})
	return data, reportError(err)
}

// reportGrams is used only to keep the legacy JSON error's marshaler identity.
type reportGrams float64

func (g reportGrams) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("carbon report total is not finite: %v", float64(g))
}

func reportError(err error) error {
	if !errors.Is(err, profile.ErrNumeric) {
		return err
	}
	// The host wraps ErrNumeric with the total's text rather than a value field.
	text, ok := strings.CutPrefix(err.Error(), profile.ErrNumeric.Error()+": usage total ")
	if !ok {
		return err
	}
	total, parseErr := strconv.ParseFloat(text, 64)
	if parseErr != nil || !(math.IsNaN(total) || math.IsInf(total, 0)) {
		return err
	}
	// Construct the wrapper explicitly so JSON encoder versions cannot change the type to *reportGrams.
	_, inner := reportGrams(total).MarshalJSON()
	return &json.MarshalerError{Type: reflect.TypeFor[reportGrams](), Err: inner}
}
