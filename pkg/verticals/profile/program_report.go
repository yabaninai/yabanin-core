package profile

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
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

// ReportOptions controls whether a report may include aggregates across organizations.
type ReportOptions struct{ AllowAggregate bool }

// ErrScope reports that a report field requires aggregate access that was not authorized.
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
		return numberField(raw)
	case "arg":
		return e.argField(raw)
	case "cardinality":
		return cardinality(raw, p)
	case "sum_usage":
		return usageField(raw, p)
	case "sum":
		return selectorField(raw, p)
	}
	return reportField{}
}

func numberField(raw jsontext.Value) reportField {
	var n struct {
		fieldHeader
		Value jsontext.Value `json:"value"`
	}
	if strict(raw, &n) != nil || n.Value.Kind() != '0' {
		return reportField{}
	}
	return constant(n.Name, string(n.Value))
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
		if p.requestDerived[f.State] && (!f.Aggregate || !args.options.AllowAggregate) {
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
		sum = p.cost.totalUsage()
	}
	return formatUsage(sum, *f.Decimals)
}

func (c *costModel) totalUsage() float64 {
	var sum float64
	for _, key := range slices.Sorted(maps.Keys(c.budgets)) {
		sum += c.budgets[key].Usage
	}
	return sum
}

func formatUsage(sum float64, decimals int) (string, error) {
	if !finite(sum) {
		return "", fmt.Errorf("%w: usage total %v", ErrNumeric, sum)
	}
	return strconv.FormatFloat(sum, 'f', decimals, 64), nil
}

type selectorSum struct {
	fieldHeader
	Keys    []string `json:"keys"`
	Default string   `json:"default"`
}

func selectorField(raw jsontext.Value, p *Program) reportField {
	var f selectorSum
	if !variant(raw, &f, "keys default") || p.cost == nil || len(f.Keys) == 0 || len(f.Keys) > 256 {
		return reportField{}
	}
	v := jsontext.Value(f.Default)
	if v.Kind() != '0' || !v.IsValid() {
		return reportField{}
	}
	n, err := strconv.ParseFloat(f.Default, 64)
	if err != nil || !finite(n) {
		return reportField{}
	}
	return reportField{f.Name, f.sum}
}

func (f selectorSum) sum(p *Program, args reportArgs) (string, error) {
	if !slices.Contains(f.Keys, args.org) {
		return f.Default, nil
	}
	if !args.options.AllowAggregate {
		return "", ErrScope
	}
	return formatUsage(p.cost.totalUsage(), 4)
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
