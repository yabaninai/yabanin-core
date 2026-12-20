package profile

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/verticals"
)

// SchemaPin binds a schema ID to an exact SHA-256 digest.
type SchemaPin struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

// ServiceProjection maps a logical input field to its name and type on the wire.
type ServiceProjection struct {
	Field string `json:"field"`
	Wire  string `json:"wire"`
	Type  string `json:"type"`
}

// ServiceDecl binds logical service semantics, never an operator's destination or credentials.
type ServiceDecl struct {
	ID             string            `json:"id"`
	Capability     string            `json:"capability"`
	MinMajor       int               `json:"min_major"`
	MaxMajor       int               `json:"max_major"`
	Input          SchemaPin         `json:"input"`
	Output         SchemaPin         `json:"output"`
	Projection     ServiceProjection `json:"projection"`
	Channel        string            `json:"channel"`
	Deadline       time.Duration     `json:"-"`
	RequestByteCap int               `json:"request_byte_cap"`
	ReplyByteCap   int               `json:"reply_byte_cap"`
	MaxInFlight    int               `json:"max_in_flight"`
	MaxCost        int64             `json:"max_cost"` // Integer micro-USD; an explicit zero permits no charge.
	Effect         string            `json:"effect"`
}

// Services returns a copy of the compiled service declarations.
func (p *Program) Services() []ServiceDecl { return slices.Clone(p.services) }

// ServiceCheck returns the referenced service ID, or empty when no check was requested.
func (p *Program) ServiceCheck() string { return p.serviceCheck }

// FindingTypes lists the finding types the program's own matchers declare.
// A service reply may only report these; it is empty for a program without matchers.
func (p *Program) FindingTypes() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(p.matchers)) {
		m := p.matchers[name]
		if m.sub != nil {
			out = append(out, m.sub.Type)
			continue
		}
		for _, r := range m.rules {
			out = append(out, r.ID)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// serviceCheck hands the step's text to the host at this pipeline position.
func (t *execution) serviceCheck() error {
	check := serviceCheckFrom(t.ctx)
	if check == nil {
		return ErrCapability
	}
	in := verticals.Request{OrgID: t.in.OrgID, ModelRequested: t.model, Prompt: t.text, SystemPrompt: t.in.SystemPrompt}
	return check(t.ctx, t.p.serviceDeclaration(), in)
}

func (p *Program) serviceDeclaration() ServiceDecl {
	for _, s := range p.services {
		if s.ID == p.serviceCheck {
			return s
		}
	}
	return ServiceDecl{}
}

func compileServices(d *programDoc, host CapabilitySet) ([]ServiceDecl, string, error) {
	if d.Version == 1 {
		return nil, "", validateV1ServiceSyntax(d)
	}
	if d.Version != 2 {
		return nil, "", invalidField("program.version")
	}
	decls, ids, err := serviceDeclarations(d.Services)
	if err != nil {
		return nil, "", err
	}
	check, err := resolveServiceCheck(d.Transform.Steps, ids)
	if err != nil {
		return nil, "", err
	}
	if len(decls) == 0 {
		return nil, "", invalidField("program.services required for version 2")
	}
	for _, s := range decls {
		if err := host.require(s.Capability, majorRange{s.MinMajor, s.MaxMajor}); err != nil {
			return nil, "", err
		}
	}
	return decls, check, nil
}

func validateV1ServiceSyntax(d *programDoc) error {
	if d.Services != nil {
		return invalidField("program.version")
	}
	for i, step := range d.Transform.Steps {
		if discriminator(step, "op") == "service_check" {
			return invalidField(fmt.Sprintf("transform.steps[%d].service_check: requires program version 2", i))
		}
	}
	return nil
}

func serviceDeclarations(raw []jsontext.Value) ([]ServiceDecl, map[string]bool, error) {
	if len(raw) > 16 {
		return nil, nil, invalidField("program.services limit")
	}
	decls := make([]ServiceDecl, len(raw))
	ids := make(map[string]bool, len(raw))
	for i, val := range raw {
		path := fmt.Sprintf("program.services[%d]", i)
		var wire struct {
			ServiceDecl
			Duration string `json:"deadline"`
		}
		wire.MaxCost = -1
		if err := strict(val, &wire); err != nil {
			if errors.Is(err, jsonv2.ErrUnknownName) {
				return nil, nil, invalidField(path + ": unknown member")
			}
			return nil, nil, invalidField(path + ": invalid value")
		}
		s := wire.ServiceDecl
		deadline, err := time.ParseDuration(wire.Duration)
		if err != nil {
			return nil, nil, invalidField(path + ".deadline")
		}
		s.Deadline = deadline
		if err := s.validate(path); err != nil {
			return nil, nil, err
		}
		if ids[s.ID] {
			return nil, nil, invalidField(path + ": duplicate id")
		}
		ids[s.ID], decls[i] = true, s
	}
	return decls, ids, nil
}

func resolveServiceCheck(steps []jsontext.Value, ids map[string]bool) (string, error) {
	if len(steps) > 32 {
		return "", invalidField("transform.steps limit")
	}
	var id string
	for i, step := range steps {
		if discriminator(step, "op") != "service_check" {
			continue
		}
		path := fmt.Sprintf("transform.steps[%d].service_check", i)
		var ref struct {
			Op string `json:"op"`
			ID string `json:"service_id"`
		}
		if strict(step, &ref) != nil {
			return "", invalidField(path + ": invalid members")
		}
		if !ids[ref.ID] {
			return "", invalidField(path + ": undeclared service")
		}
		if id != "" {
			return "", invalidField(path + ": multiple service_check steps")
		}
		id = ref.ID
	}
	return id, nil
}

var wireField = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

func (p ServiceProjection) valid() bool {
	return p.Field == "prompt" && p.Type == "string" && wireField.MatchString(p.Wire)
}

func (s ServiceDecl) validate(path string) error {
	switch {
	case !packfile.ValidID(s.ID):
		return invalidField(path + ".id")
	case s.Capability != "remote_evaluate":
		return invalidField(path + ".capability")
	case s.Channel != "chat_input_text":
		return invalidField(path + ".channel")
	case s.Effect != "mandatory" && s.Effect != "advisory":
		return invalidField(path + ".effect")
	case !s.Projection.valid():
		return invalidField(path + ".projection")
	}
	if err := s.Input.validate(path + ".input"); err != nil {
		return err
	}
	if err := s.Output.validate(path + ".output"); err != nil {
		return err
	}
	return s.validateLimits(path)
}

func (s SchemaPin) validate(path string) error {
	if !packfile.ValidID(s.ID) {
		return invalidField(path + ".id")
	}
	if !packfile.ValidDigest(s.SHA256) {
		return invalidField(path + ".sha256")
	}
	return nil
}

func (s ServiceDecl) validateLimits(path string) error {
	switch {
	case s.Deadline <= 0 || s.Deadline > 30*time.Second:
		return invalidField(path + ".deadline")
	case s.RequestByteCap <= 0 || s.RequestByteCap > 1<<20:
		return invalidField(path + ".request_byte_cap")
	case s.ReplyByteCap <= 0 || s.ReplyByteCap > 1<<20:
		return invalidField(path + ".reply_byte_cap")
	case s.MaxInFlight <= 0 || s.MaxInFlight > 64:
		return invalidField(path + ".max_in_flight")
	case s.MaxCost < 0:
		return invalidField(path + ".max_cost")
	}
	return nil
}
