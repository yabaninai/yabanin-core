package carbon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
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
type reportGrams string

func (g reportGrams) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("carbon report total is not finite: %s", g)
}

func reportError(err error) error {
	if !errors.Is(err, profile.ErrNumeric) {
		return err
	}
	// The host wraps ErrNumeric with the total's text rather than a value field.
	total, _ := strings.CutPrefix(err.Error(), profile.ErrNumeric.Error()+": usage total ")
	switch total {
	case "NaN", "+Inf", "-Inf":
		g := reportGrams(total)
		_, inner := g.MarshalJSON()
		return &json.MarshalerError{Type: reflect.TypeFor[reportGrams](), Err: inner}
	default:
		return err
	}
}
