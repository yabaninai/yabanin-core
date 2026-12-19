package profile

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// ErrCapability means a required implementation or declared operation is unavailable.
var ErrCapability = errors.New("vertical profile: capability unavailable")

type programDoc struct {
	Requires  map[string]majorRange     `json:"requires"`
	Version   int                       `json:"version"`
	Services  []jsontext.Value          `json:"services"`
	State     map[string]jsontext.Value `json:"state"`
	Matchers  map[string]jsontext.Value `json:"matchers"`
	Evaluate  evaluation                `json:"evaluate"`
	Transform pipeline                  `json:"transform"`
	Report    export                    `json:"report"`
	Estimate  jsontext.Value            `json:"estimate"`
}

// Program is a verified instruction set and its private mutable records. Do not copy it.
type Program struct {
	mu             sync.RWMutex
	epoch          uint64
	sets           map[string]map[string]bool
	tables         map[string]map[string]string
	requestDerived map[string]bool
	matchers       map[string]*detector
	evaluation     evaluation
	pipeline       pipeline
	export         export
	cost           *costModel
	services       []ServiceDecl
	serviceCheck   string
}

// Program returns the instance's verified program, or ErrCapability if none is declared.
func (p *Pack) Program() (*Program, error) {
	if p == nil || p.id == "" {
		return nil, ErrUnavailable
	}
	if p.program == nil {
		return nil, ErrCapability
	}
	return p.program, nil
}

func strict(raw jsontext.Value, out any) error {
	return jsonv2.Unmarshal(raw, out, jsonv2.RejectUnknownMembers(true))
}

// A variant accepts only its own members; zero-valued required operands must still be explicit.
func variant(raw jsontext.Value, out any, required string) bool {
	var fields map[string]jsontext.Value
	if strict(raw, out) != nil || strict(raw, &fields) != nil {
		return false
	}
	for _, key := range strings.Fields(required) {
		if fields[key] == nil {
			return false
		}
	}
	return true
}

func discriminator(raw jsontext.Value, key string) string {
	var fields map[string]jsontext.Value
	var tag string
	if strict(raw, &fields) != nil || strict(fields[key], &tag) != nil {
		return ""
	}
	return tag
}

func invalidField(path string) error { return fmt.Errorf("%w: %s", ErrInvalid, path) }

func invalidOperator(path, field, tag string, known ...string) error {
	if slices.Contains(known, tag) {
		return invalidField(path + "." + tag)
	}
	return invalidField(path + "." + field)
}

func compileProgram(raw jsontext.Value, host CapabilitySet) (*Program, error) {
	var d programDoc
	if !variant(raw, &d, "version evaluate transform report") || hasNull(raw) {
		return nil, invalidField("program")
	}
	services, check, err := compileServices(&d, host)
	if err != nil {
		return nil, err
	}
	p := &Program{sets: make(map[string]map[string]bool), tables: make(map[string]map[string]string), matchers: make(map[string]*detector), evaluation: d.Evaluate, pipeline: d.Transform, export: d.Report}
	p.services, p.serviceCheck = services, check
	if err := d.resolve(host); err != nil {
		return nil, err
	}
	if err := p.compileFields(&d); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Program) compileFields(d *programDoc) error {
	if d.Estimate != nil {
		var err error
		p.cost, err = compileCost(d.Estimate)
		if err != nil {
			return err
		}
	}
	if err := p.loadDefinitions(d); err != nil {
		return err
	}
	p.requestDerived = make(map[string]bool)
	if err := p.evaluation.compile(p); err != nil {
		return err
	}
	if err := p.pipeline.compile(p); err != nil {
		return err
	}
	if !p.export.compile(p) {
		return invalidField("program.report.fields")
	}
	return p.pipeline.validateEffect()
}

func hasNull(raw jsontext.Value) bool {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	for dec.PeekKind() != 0 {
		t, err := dec.ReadToken()
		if err != nil || t.Kind() == 'n' {
			return true
		}
	}
	return false
}

func (p *Program) loadDefinitions(d *programDoc) error {
	if len(d.Matchers) > 16 || len(d.State) > 16 {
		return invalidField("program.state or program.matchers")
	}
	for name, raw := range d.State {
		if !token.MatchString(name) || !p.declareState(name, raw) {
			return invalidField("program.state.kind")
		}
	}
	for name, raw := range d.Matchers {
		m := compileDetector(raw)
		if !token.MatchString(name) || m == nil {
			return invalidOperator("program.matchers", "kind", discriminator(raw, "kind"), "substring", "re2")
		}
		p.matchers[name] = m
	}
	return nil
}

func (p *Program) declareState(name string, raw jsontext.Value) bool {
	switch discriminator(raw, "kind") {
	case "string_set":
		var s struct {
			Kind  string `json:"kind"`
			Empty string `json:"empty"`
		}
		if strict(raw, &s) != nil || s.Empty != "allow" {
			return false
		}
		p.sets[name] = make(map[string]bool)
	case "string_map":
		var s struct {
			Kind string `json:"kind"`
		}
		if strict(raw, &s) != nil {
			return false
		}
		p.tables[name] = make(map[string]string)
	default:
		return false
	}
	return true
}

// Add inserts an exact string into the named set, subject to record limits.
func (p *Program) Add(name, value string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sets[name]
	if s == nil {
		return ErrCapability
	}
	if !recordFits(s, value, "") {
		return ErrLimit
	}
	s[strings.Clone(value)] = true
	p.epoch++
	return nil
}

// Remove deletes an exact string from the named set; absent entries are accepted.
func (p *Program) Remove(name, value string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sets[name]
	if s == nil {
		return ErrCapability
	}
	delete(s, value)
	p.epoch++
	return nil
}

// Contains checks exact membership in the named set, treating an empty set as unrestricted.
func (p *Program) Contains(name, value string) (bool, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s := p.sets[name]
	if s == nil {
		return false, ErrCapability
	}
	return member(s, value), nil
}
func member(s map[string]bool, value string) bool { return len(s) == 0 || s[value] }

// Size returns the number of entries in a named set or map.
func (p *Program) Size(name string) (int, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.size(name)
}
func (p *Program) size(name string) (int, error) {
	if s := p.sets[name]; s != nil {
		return len(s), nil
	}
	if m := p.tables[name]; m != nil {
		return len(m), nil
	}
	return 0, ErrCapability
}

func quotedMessage(s string) bool {
	if !validText(s, 256) {
		return false
	}
	verbs := strings.ReplaceAll(s, "%%", "")
	return strings.Count(verbs, "%") == 1 && strings.Contains(verbs, "%q")
}
