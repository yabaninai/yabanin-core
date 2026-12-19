package profile

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
)

type export struct {
	Encoding string           `json:"encoding"`
	Fields   []jsontext.Value `json:"fields"`
	compiled []reportField
}
type fieldHeader struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
}
type reportField struct {
	name  string
	value func(*Program, reportArgs) (string, error)
}
type ReportOptions struct{ AllowAggregate bool }

var ErrScope = errors.New("vertical profile: aggregate report not authorized")

type reportArgs struct {
	org, from, until string
	options          ReportOptions
}

func (e *export) compile(p *Program) bool {
	if e.Encoding != "legacy_raw_strings" && e.Encoding != "json_v1" {
		return false
	}
	if len(e.Fields) == 0 || len(e.Fields) > 32 {
		return false
	}
	seen := map[string]bool{}
	for _, raw := range e.Fields {
		f := e.field(raw, p)
		if f.value == nil || !token.MatchString(f.name) || seen[f.name] {
			return false
		}
		seen[f.name] = true
		e.compiled = append(e.compiled, f)
	}
	e.Fields = nil
	return true
}
func (e *export) field(raw jsontext.Value, p *Program) reportField {
	switch discriminator(raw, "kind") {
	case "string":
		var s struct {
			fieldHeader
			Value string `json:"value"`
		}
		if variant(raw, &s, "value") && len(s.Value) <= 512 {
			return constant(s.Name, encodedString(s.Value))
		}
	case "number":
		var n struct {
			fieldHeader
			Value jsontext.Value `json:"value"`
		}
		if strict(raw, &n) == nil && n.Value.Kind() == '0' {
			return constant(n.Name, string(n.Value))
		}
	case "arg":
		return e.argField(raw)
	case "cardinality":
		return cardinality(raw, p)
	case "sum_usage":
		return usageField(raw, p)
	}
	return reportField{}
}
func constant(name, val string) reportField {
	return reportField{name, func(*Program, reportArgs) (string, error) { return val, nil }}
}
func encodedString(s string) string { b, _ := json.Marshal(s); return string(b) }
func (e *export) argField(raw jsontext.Value) reportField {
	var f struct {
		fieldHeader
		Arg string `json:"arg"`
	}
	if strict(raw, &f) != nil || !slices.Contains([]string{"org_id", "from", "until"}, f.Arg) {
		return reportField{}
	}
	return reportField{f.Name, func(_ *Program, args reportArgs) (string, error) {
		v := args.get(f.Arg)
		if e.Encoding == "legacy_raw_strings" {
			return `"` + v + `"`, nil
		}
		return encodedString(v), nil
	}}
}
func (a reportArgs) get(key string) string {
	switch key {
	case "org_id":
		return a.org
	case "from":
		return a.from
	default:
		return a.until
	}
}
func cardinality(raw jsontext.Value, p *Program) reportField {
	var f struct {
		fieldHeader
		State     string `json:"state"`
		Aggregate bool   `json:"aggregate"`
	}
	if strict(raw, &f) != nil {
		return reportField{}
	}
	if _, err := p.size(f.State); err != nil {
		return reportField{}
	}
	return reportField{f.Name, func(p *Program, args reportArgs) (string, error) {
		if p.requestDerived[f.State] && !(f.Aggregate && args.options.AllowAggregate) {
			return "", ErrScope
		}
		n, err := p.size(f.State)
		return strconv.Itoa(n), err
	}}
}

type sumField struct {
	fieldHeader
	Aggregate bool `json:"aggregate"`
	Decimals  *int `json:"decimals"`
}

func usageField(raw jsontext.Value, p *Program) reportField {
	var f sumField
	if strict(raw, &f) != nil || p.cost == nil || !precision(f.Decimals) {
		return reportField{}
	}
	return reportField{f.Name, f.sum}
}
func (f sumField) sum(p *Program, args reportArgs) (string, error) {
	sum := p.cost.budget(args.org).Usage
	if f.Aggregate && args.options.AllowAggregate {
		sum = 0
		for _, key := range slices.Sorted(maps.Keys(p.cost.budgets)) {
			sum += p.cost.budgets[key].Usage
		}
	}
	if !finite(sum) {
		return "", ErrNumeric
	}
	return strconv.FormatFloat(sum, 'f', *f.Decimals, 64), nil
}

// Report permits aggregate fields only when the adapter has authorized the caller.
func (p *Program) Report(org, from, until string, options ReportOptions) ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var b strings.Builder
	b.WriteByte('{')
	args := reportArgs{org, from, until, options}
	for i, f := range p.export.compiled {
		v, err := f.value(p, args)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(encodedString(f.name))
		b.WriteByte(':')
		b.WriteString(v)
	}
	b.WriteByte('}')
	return []byte(b.String()), nil
}
