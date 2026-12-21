package profile

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/reireirei/yabanin/pkg/verticals"
)

type pipeline struct {
	readsText bool
	Conflict  *string `json:"conflict"`
	Effect    string  `json:"effect"`
	rewrites  []expression
	Init      string             `json:"metadata_init"`
	Steps     []jsontext.Value   `json:"steps"`
	Response  *responseSelection `json:"response"`
	actions   []action
}
type responseSelection struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
}

func (s responseSelection) valid() bool {
	return (s.Model == "requested" || s.Model == "selected") && (s.Prompt == "original" || s.Prompt == "rewritten")
}

type action func(*execution) error

type policyDenial string

func (d policyDenial) Error() string { return string(d) }

type pendingPut struct {
	table      string
	key, value string
}
type execution struct {
	ctx         context.Context
	p           *Program
	in          verticals.Request
	model, text string
	metadata    map[string]string
	puts        []pendingPut
	found       map[string][]Finding
	w           *workBudget
}

func (t *execution) find(name string) ([]Finding, error) {
	if f, ok := t.found[name]; ok {
		return f, nil
	}
	f, err := t.p.matchers[name].find(t.in, t.w)
	if err != nil {
		return nil, err
	}
	t.found[name] = f
	return f, nil
}

func (x *pipeline) compile(p *Program) error {
	if x.Init != "on_write" && x.Init != "on_success" {
		return invalidField("transform.metadata_init")
	}
	if x.Steps == nil || len(x.Steps) > 32 {
		return invalidField("transform.steps")
	}
	if x.Response != nil && !x.Response.valid() {
		return invalidField("transform.response")
	}
	for _, raw := range x.Steps {
		if err := x.compileStep(raw, p); err != nil {
			return err
		}
	}
	x.Steps = nil
	return nil
}
func (x *pipeline) compileStep(raw jsontext.Value, p *Program) error {
	op := discriminator(raw, "op")
	if op == "service_check" && p.serviceCheck != "" {
		x.actions = append(x.actions, (*execution).serviceCheck)
		return nil
	}
	if op == "substitute_if_over" {
		if err := validateNumbers(raw, "missing_current", "fraction"); err != nil {
			return err
		}
	}
	if !x.add(raw, p) {
		return invalidOperator("transform.steps", "op", op, "require_member", "annotate", "redact", "put_on_match", "substitute_if_over")
	}
	if op == "substitute_if_over" || discriminator(raw, "matcher") != "" {
		x.readsText = true
	}
	return nil
}
func (x *pipeline) add(raw jsontext.Value, p *Program) bool {
	op := discriminator(raw, "op")
	if op == "require_member" {
		var c check
		if !c.compile(raw, p) {
			return false
		}
		x.actions = append(x.actions, c.require)
		return true
	}
	run := compileAction(op, raw, p)
	if run == nil {
		return false
	}
	x.actions = append(x.actions, run)
	if op == "redact" {
		x.rewrites = append(x.rewrites, p.matchers[discriminator(raw, "matcher")].rules...)
	}
	return true
}
func compileAction(op string, raw jsontext.Value, p *Program) action {
	switch op {
	case "annotate":
		var a annotation
		if strict(raw, &a) == nil && a.valid(p) {
			return a.apply
		}
	case "redact":
		var r rewrite
		if r.compile(raw, p) {
			return r.apply
		}
	case "put_on_match":
		var put insertion
		if put.compile(raw, p) {
			p.requestDerived[put.State] = true
			return put.apply
		}
	case "substitute_if_over":
		var s substitution
		if s.compile(raw, p) {
			return s.apply
		}
	}
	return nil
}
func (c check) require(t *execution) error {
	t.p.mu.RLock()
	defer t.p.mu.RUnlock()
	v := keyValue(c.Field, t.in.OrgID, t.in.ModelRequested)
	if !member(t.p.sets[c.State], v) {
		return policyDenial(fmt.Sprintf(c.Message, v))
	}
	return nil
}

func (p *Program) transform(ctx context.Context, in verticals.Request) (verticals.Response, error) {
	return p.run(ctx, in, nil)
}

// TransformWithCounts counts findings by declared type, independently of mutable response metadata.
func (p *Program) TransformWithCounts(ctx context.Context, in verticals.Request) (verticals.Response, map[string]int, error) {
	counts := make(map[string]int)
	out, err := p.run(ctx, in, counts)
	return out, counts, err
}

func (p *Program) run(ctx context.Context, in verticals.Request, counts map[string]int) (verticals.Response, error) {
	w, err := p.transformBudget(in)
	if err != nil {
		return verticals.Response{Deny: true}, err
	}
	if len(p.pipeline.actions) == 0 && p.pipeline.Effect == "" {
		return verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt, Metadata: in.Metadata}, nil
	}
	p.mu.RLock()
	epoch := p.epoch
	p.mu.RUnlock()
	t := execution{ctx: ctx, in: in, p: p, model: in.ModelRequested, text: in.Prompt, found: map[string][]Finding{}, w: &w}
	if counts != nil {
		defer t.countFindings(counts)
	}
	for _, run := range p.pipeline.actions {
		if err := run(&t); err != nil {
			var reason policyDenial
			if errors.As(err, &reason) {
				return verticals.Response{Deny: true, DenyReason: string(reason)}, err
			}
			return verticals.Response{Deny: true}, err
		}
	}
	if err := t.verifyEffect(); err != nil {
		return verticals.Response{Deny: true}, err
	}
	return t.commitAt(epoch)
}

func (t *execution) countFindings(counts map[string]int) {
	for _, findings := range t.found {
		for _, f := range findings {
			counts[f.Type]++
		}
	}
}

func (t *execution) commitAt(epoch uint64) (verticals.Response, error) {
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	if epoch != t.p.epoch {
		return verticals.Response{Deny: true}, ErrConcurrent
	}
	return t.commit()
}
func (t *execution) validatePuts() error {
	additions := map[string]map[string]bool{}
	for _, put := range t.puts {
		table := t.p.tables[put.table]
		if !recordFits(table, put.key, put.value) {
			return ErrLimit
		}
		if _, ok := table[put.key]; ok {
			continue
		}
		if additions[put.table] == nil {
			additions[put.table] = map[string]bool{}
		}
		additions[put.table][put.key] = true
		if len(additions[put.table]) > maxRecords-len(table) {
			return ErrLimit
		}
	}
	return nil
}
func (t *execution) commit() (verticals.Response, error) {
	if err := t.validatePuts(); err != nil {
		return verticals.Response{Deny: true}, err
	}
	metadata := t.in.Metadata
	x := &t.p.pipeline
	init := x.Init == "on_success"
	if metadata == nil && (len(t.metadata) > 0 || init) {
		metadata = make(map[string]string)
	}
	maps.Copy(metadata, t.metadata)
	for _, put := range t.puts {
		t.p.tables[put.table][strings.Clone(put.key)] = put.value
	}
	resp := verticals.Response{Model: t.model, Prompt: t.text, Metadata: metadata}
	if x.Response != nil {
		x.Response.selectFields(t.in, &resp)
	}
	return resp, nil
}
func (s responseSelection) selectFields(in verticals.Request, out *verticals.Response) {
	if s.Model == "requested" {
		out.Model = in.ModelRequested
	}
	if s.Prompt == "original" {
		out.Prompt = in.Prompt
	}
}

// Stage writes until every step succeeds, including guards later in the pipeline.
func (t *execution) annotate(key, value string) {
	if t.metadata == nil {
		t.metadata = make(map[string]string)
	}
	t.metadata[key] = value
}

type annotation struct {
	Op       string            `json:"op"`
	Matcher  *string           `json:"matcher"`
	Literals map[string]string `json:"literals"`
	CountKey *string           `json:"count_key"`
}

func (a annotation) valid(p *Program) bool {
	if a.Matcher != nil && p.matchers[*a.Matcher] == nil {
		return false
	}
	if a.CountKey != nil && (!token.MatchString(*a.CountKey) || a.Matcher == nil) {
		return false
	}
	if len(a.Literals) > 16 || (len(a.Literals) == 0 && a.CountKey == nil) {
		return false
	}
	return validLiterals(a.Literals, a.CountKey)
}
func validLiterals(m map[string]string, count *string) bool {
	for k, v := range m {
		if !token.MatchString(k) || (count != nil && k == *count) || len(v) > 256 {
			return false
		}
	}
	return true
}
func (a annotation) apply(t *execution) error {
	var f []Finding
	if a.Matcher != nil {
		var err error
		f, err = t.find(*a.Matcher)
		if err != nil {
			return err
		}
		if len(f) == 0 {
			return nil
		}
	}
	for key, value := range a.Literals {
		t.annotate(key, value)
	}
	if a.CountKey != nil {
		t.annotate(*a.CountKey, strconv.Itoa(len(f)))
	}
	return nil
}

type rewrite struct {
	Op        string `json:"op"`
	Matcher   string `json:"matcher"`
	CountFrom string `json:"count_from"`
	CountKey  string `json:"count_key"`
	TypesKey  string `json:"types_key"`
}

func (r *rewrite) compile(raw jsontext.Value, p *Program) bool {
	if strict(raw, r) != nil {
		return false
	}
	m := p.matchers[r.Matcher]
	if m == nil || m.sub != nil || r.CountFrom != "original" {
		return false
	}
	if r.TypesKey != "" && (!token.MatchString(r.TypesKey) || r.TypesKey == r.CountKey) {
		return false
	}
	return r.CountKey == "" || token.MatchString(r.CountKey)
}
func (r rewrite) apply(t *execution) error {
	f, err := t.find(r.Matcher)
	if err != nil {
		return err
	}
	if len(f) > 0 {
		if r.CountKey != "" {
			t.annotate(r.CountKey, strconv.Itoa(len(f)))
		}
		if r.TypesKey != "" {
			t.annotate(r.TypesKey, distinctTypes(f))
		}
	}
	text, err := t.p.matchers[r.Matcher].rewrite(t.text, t.w)
	t.text = text
	return err
}
func distinctTypes(f []Finding) string {
	seen := map[string]bool{}
	var types []string
	for _, v := range f {
		if !seen[v.Type] {
			types = append(types, v.Type)
			seen[v.Type] = true
		}
	}
	return strings.Join(types, ",")
}

type insertion struct {
	Op      string `json:"op"`
	Matcher string `json:"matcher"`
	State   string `json:"state"`
	Field   string `json:"field"`
	Prefix  string `json:"prefix"`
	Bytes   int    `json:"bytes"`
	Value   string `json:"value"`
}

func (i *insertion) compile(raw jsontext.Value, p *Program) bool {
	return variant(raw, i, "op matcher state field prefix bytes value") && p.tables[i.State] != nil && p.matchers[i.Matcher] != nil && keyField(i.Field) && i.Bytes >= 0 && i.Bytes <= 256 && len(i.Prefix) <= 128 && len(i.Value) <= 256
}
func (i insertion) apply(t *execution) error {
	f, err := t.find(i.Matcher)
	if err != nil {
		return err
	}
	if len(f) > 0 {
		v := keyValue(i.Field, t.in.OrgID, t.in.ModelRequested)
		key := i.Prefix + v[:min(i.Bytes, len(v))]
		t.puts = append(t.puts, pendingPut{i.State, key, i.Value})
	}
	return nil
}
