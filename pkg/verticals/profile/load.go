package profile

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/policy"
)

var (
	// ErrUnavailable indicates a missing, unreadable or unsafe file.
	ErrUnavailable = errors.New("vertical profile: file unavailable")
	// ErrDigestMismatch indicates an invalid pin or unexpected file bytes.
	ErrDigestMismatch = errors.New("vertical profile: digest mismatch")
	// ErrInvalid indicates an invalid document or a mismatched identity.
	ErrInvalid = errors.New("vertical profile: invalid document or identity")

	token   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	country = regexp.MustCompile(`^[A-Z]{2}$`)
)

type document struct {
	SchemaVersion string         `json:"schema_version"`
	PackID        string         `json:"pack_id"`
	PackVersion   string         `json:"pack_version"`
	Region        policy.Region  `json:"region"`
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Defaults      defaults       `json:"defaults"`
	Transform     jsontext.Value `json:"transform"`
	Report        jsontext.Value `json:"report"`
	Program       jsontext.Value `json:"program"`
}

type defaults struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   *bool           `json:"cross_border_allowed"`
	BlacklistedCountries jsontext.Value  `json:"blacklisted_countries"`
}

type transform struct {
	Source   string            `json:"source"`
	Markers  []string          `json:"markers"`
	Action   string            `json:"action"`
	Metadata map[string]string `json:"metadata"`
	Deny     jsontext.Value    `json:"deny"`
}

type denial struct {
	MarkerKey    string `json:"marker_key"`
	ReasonPrefix string `json:"reason_prefix"`
	ReasonSuffix string `json:"reason_suffix"`
	ErrorPrefix  string `json:"error_prefix"`
}

type reportLabels struct {
	Vertical   string `json:"vertical"`
	Compliance string `json:"compliance"`
}

// Load verifies the raw SHA-256 and selected identity of dir/<id>.json.
// The directory must be absolute. Loading does not register or enable a pack.
func Load(dir, id string, region policy.Region, digest string) (*Pack, error) {
	return LoadForHost(dir, id, region, digest, DefaultCapabilities())
}

// LoadLegacy verifies the same pinned bytes but admits only marker-based profiles.
func LoadLegacy(dir, id string, region policy.Region, digest string) (*Pack, error) {
	return load(dir, id, region, digest, true, DefaultCapabilities())
}

// LoadServiceProgram verifies like Load and admits a program that declares
// services: the caller executes their checks itself (remote_evaluate major 1).
func LoadServiceProgram(dir, id string, region policy.Region, digest string) (*Pack, error) {
	return LoadForHost(dir, id, region, digest, DefaultCapabilities().WithRemoteEvaluate(1))
}

// LoadForHost verifies like Load against the capabilities of the host that will
// run the program. Only a host that discharges a capability's checks itself
// may grant that capability.
func LoadForHost(dir, id string, region policy.Region, digest string, host CapabilitySet) (*Pack, error) {
	return load(dir, id, region, digest, false, host)
}

func load(dir, id string, region policy.Region, digest string, legacyOnly bool, host CapabilitySet) (*Pack, error) {
	data, err := readPinned(dir, id, digest)
	if err != nil {
		return nil, err
	}
	var doc document
	if jsonv2.Unmarshal(data, &doc, jsonv2.RejectUnknownMembers(true)) != nil || !doc.validHeader(id, region) {
		return nil, ErrInvalid
	}
	if legacyOnly && doc.Program != nil {
		return nil, invalidField("unsupported program in legacy adapter")
	}
	rules, err := doc.Defaults.rules(doc.Program != nil)
	if err != nil {
		return nil, err
	}
	p := &Pack{
		id: doc.PackID, version: doc.PackVersion, region: doc.Region,
		name: doc.Name, description: doc.Description,
		defaults: rules,
	}
	if err := doc.bind(p, host); err != nil {
		return nil, err
	}
	return p, nil
}

func (d *document) bind(p *Pack, host CapabilitySet) error {
	if d.Program != nil {
		if d.Transform != nil || d.Report != nil {
			return ErrInvalid
		}
		var err error
		p.program, err = compileProgram(d.Program, host)
		return err
	}
	var t transform
	if strict(d.Transform, &t) != nil || strict(d.Report, &p.report) != nil {
		return ErrInvalid
	}
	if !token.MatchString(p.report.Vertical) || !token.MatchString(p.report.Compliance) {
		return ErrInvalid
	}
	var err error
	p.matcher, err = t.compile()
	return err
}

func readPinned(dir, id, digest string) ([]byte, error) {
	if !packfile.ValidID(id) {
		return nil, ErrInvalid
	}
	if !packfile.ValidDigest(digest) {
		return nil, ErrDigestMismatch
	}
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return nil, ErrUnavailable
	}
	data, err := packfile.ReadPinned(root, id+".json", digest)
	closeErr := root.Close()
	if errors.Is(err, packfile.ErrDigestMismatch) {
		return nil, ErrDigestMismatch
	}
	if err != nil || closeErr != nil {
		return nil, ErrUnavailable
	}
	return data, nil
}

func (d *document) validHeader(id string, region policy.Region) bool {
	return d.SchemaVersion == "vertical.profile.v1" && d.PackID == id && d.Region == region &&
		(region == policy.RegionGlobal || country.MatchString(string(region))) && token.MatchString(d.PackVersion) &&
		validText(d.Name, 128) && validText(d.Description, 512)
}

func validText(s string, limit int) bool {
	return s != "" && len(s) <= limit && strings.TrimSpace(s) == s &&
		!strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

func validList[T ~string](items []T, pattern *regexp.Regexp) bool {
	if len(items) == 0 || len(items) > 256 {
		return false
	}
	seen := make(map[T]bool, len(items))
	for _, value := range items {
		if seen[value] || !pattern.MatchString(string(value)) {
			return false
		}
		seen[value] = true
	}
	return true
}

var programRegion = regexp.MustCompile(`^([A-Z]{2}|GLOBAL)$`)

func (d *defaults) rules(program bool) (policy.ResidencyRule, error) {
	regions := country
	if program {
		regions = programRegion
	}
	if d.CrossBorderAllowed == nil || !regions.MatchString(string(d.DataResidency)) ||
		!validList(d.AllowedJurisdictions, regions) || !validList(d.AllowedModelFamilies, token) {
		return policy.ResidencyRule{}, ErrInvalid
	}
	blocked, err := d.blocked(program)
	if err != nil {
		return policy.ResidencyRule{}, err
	}
	return policy.ResidencyRule{
		AllowedJurisdictions: d.AllowedJurisdictions, AllowedModelFamilies: d.AllowedModelFamilies,
		DataResidency: d.DataResidency, CrossBorderAllowed: *d.CrossBorderAllowed,
		BlacklistedCountries: blocked,
	}, nil
}

func (d *defaults) blocked(program bool) ([]policy.Region, error) {
	if d.BlacklistedCountries == nil {
		return nil, nil
	}
	var out []policy.Region
	if strict(d.BlacklistedCountries, &out) != nil {
		return nil, ErrInvalid
	}
	if program && out != nil && len(out) == 0 {
		return out, nil
	}
	if !validList(out, country) {
		return nil, ErrInvalid
	}
	return out, nil
}

func (t *transform) compile() (matcher, error) {
	if t.Source != "prompt" && t.Source != "prompt_system" {
		return matcher{}, ErrInvalid
	}
	if len(t.Metadata) == 0 || len(t.Metadata) > 16 {
		return matcher{}, ErrInvalid
	}
	for key, value := range t.Metadata {
		if !token.MatchString(key) || !validText(value, 256) {
			return matcher{}, ErrInvalid
		}
	}
	terms, err := compileMarkers(t.Markers)
	if err != nil {
		return matcher{}, err
	}
	deny, err := t.denial()
	if err != nil {
		return matcher{}, err
	}
	return matcher{source: t.Source, markers: terms, metadata: t.Metadata, deny: deny}, nil
}

func compileMarkers(terms []string) ([]marker, error) {
	if len(terms) == 0 || len(terms) > 64 {
		return nil, ErrInvalid
	}
	seen := make(map[string]bool, len(terms))
	out := make([]marker, 0, len(terms))
	for _, term := range terms {
		folded := strings.ToLower(term)
		if !validText(term, 128) || seen[folded] {
			return nil, ErrInvalid
		}
		seen[folded] = true
		out = append(out, marker{literal: term, folded: folded})
	}
	return out, nil
}

func (t *transform) denial() (denial, error) {
	if t.Action == "annotate" && t.Deny == nil {
		return denial{}, nil
	}
	var d denial
	if t.Action != "deny" || jsonv2.Unmarshal(t.Deny, &d, jsonv2.RejectUnknownMembers(true)) != nil {
		return denial{}, ErrInvalid
	}
	if _, exists := t.Metadata[d.MarkerKey]; exists || !token.MatchString(d.MarkerKey) {
		return denial{}, ErrInvalid
	}
	if !validText(d.ReasonPrefix, 256) || !validText(d.ReasonSuffix, 256) || !validText(d.ErrorPrefix, 256) {
		return denial{}, ErrInvalid
	}
	return d, nil
}
