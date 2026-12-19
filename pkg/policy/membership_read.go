package policy

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/reireirei/yabanin/internal/packfile"
)

// MaxMembershipBytes bounds the full document including surrounding whitespace.
const MaxMembershipBytes = 64 << 10

var (
	membershipRegion = regexp.MustCompile(`^[A-Z]{2}$`)
	membershipToken  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

type membershipDocument struct {
	SchemaVersion string             `json:"schema_version"`
	PackID        string             `json:"pack_id"`
	PackVersion   string             `json:"pack_version"`
	Region        Region             `json:"region"`
	Defaults      membershipDefaults `json:"defaults"`
	Checks        []membershipCheck  `json:"checks"`
}

type membershipDefaults struct {
	AllowedJurisdictions []Region       `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string       `json:"allowed_model_families"`
	DataResidency        Region         `json:"data_residency"`
	CrossBorderAllowed   *bool          `json:"cross_border_allowed"`
	BlacklistedCountries jsontext.Value `json:"blacklisted_countries"`
}

// LoadMembership verifies the exact bytes of <id>.json before accepting its
// declared identity. The caller supplies the trusted SHA-256 and owns root.
func LoadMembership(root *os.Root, id string, region Region, digest string) (*MembershipPack, error) {
	if !packfile.ValidID(id) {
		return nil, errors.New("membership: invalid local pack ID")
	}
	data, err := packfile.ReadPinned(root, id+".json", digest)
	if err != nil {
		return nil, err
	}
	pack, err := ReadMembership(data)
	if err != nil {
		return nil, err
	}
	if pack.ID() != id || pack.Region() != region {
		return nil, errors.New("membership: document identity does not match the selected pack")
	}
	return pack, nil
}

// ReadMembership validates a policy.membership.v1 document from caller-supplied
// bytes. The caller controls integrity checks, registration and activation.
func ReadMembership(data []byte) (*MembershipPack, error) {
	if len(data) > MaxMembershipBytes {
		return nil, fmt.Errorf("membership: document exceeds %d bytes", MaxMembershipBytes)
	}
	var doc membershipDocument
	if err := jsonv2.Unmarshal(data, &doc, jsonv2.RejectUnknownMembers(true)); err != nil {
		return nil, errors.New("membership: invalid document")
	}
	if doc.SchemaVersion != "policy.membership.v1" {
		return nil, errors.New("membership: unsupported schema")
	}
	if !membershipToken.MatchString(doc.PackID) || !membershipToken.MatchString(doc.PackVersion) || !membershipRegion.MatchString(string(doc.Region)) {
		return nil, errors.New("membership: invalid pack identity or region")
	}
	rules, err := doc.Defaults.rules()
	if err != nil {
		return nil, err
	}
	if err := validateMembershipChecks(doc.Checks, rules); err != nil {
		return nil, err
	}
	return &MembershipPack{
		id: doc.PackID, version: doc.PackVersion, region: doc.Region,
		defaults: rules, checks: doc.Checks,
	}, nil
}

func (d membershipDefaults) rules() (ResidencyRule, error) {
	if d.CrossBorderAllowed == nil || !membershipRegion.MatchString(string(d.DataResidency)) {
		return ResidencyRule{}, errors.New("membership: invalid residency settings")
	}
	if !validMembers(d.AllowedJurisdictions, membershipRegion) || !validMembers(d.AllowedModelFamilies, membershipToken) {
		return ResidencyRule{}, errors.New("membership: invalid allowed jurisdictions or families")
	}
	var blocked []Region
	if d.BlacklistedCountries != nil {
		if err := jsonv2.Unmarshal(d.BlacklistedCountries, &blocked); err != nil || !validMembers(blocked, membershipRegion) {
			return ResidencyRule{}, errors.New("membership: invalid blocked countries")
		}
	}
	return ResidencyRule{
		AllowedJurisdictions: d.AllowedJurisdictions, AllowedModelFamilies: d.AllowedModelFamilies,
		DataResidency: d.DataResidency, CrossBorderAllowed: *d.CrossBorderAllowed,
		BlacklistedCountries: blocked,
	}, nil
}

func validMembers[T ~string](values []T, pattern *regexp.Regexp) bool {
	if len(values) == 0 || len(values) > 256 {
		return false
	}
	seen := make(map[T]bool, len(values))
	for _, value := range values {
		if seen[value] || !pattern.MatchString(string(value)) {
			return false
		}
		seen[value] = true
	}
	return true
}

func validateMembershipChecks(checks []membershipCheck, defaults ResidencyRule) error {
	required := map[string]bool{"jurisdiction": true, "family": true}
	if defaults.BlacklistedCountries != nil {
		required["blacklist"] = true
	}
	if len(checks) != len(required) {
		return errors.New("membership: expected one check per list")
	}
	for _, check := range checks {
		if !required[check.Kind] {
			return errors.New("membership: unknown, duplicate or unconfigured check")
		}
		delete(required, check.Kind)
		reason := check.Reason
		if reason == "" || len(reason) > 512 || strings.TrimSpace(reason) != reason || strings.IndexFunc(reason, unicode.IsControl) >= 0 {
			return errors.New("membership: invalid denial reason")
		}
	}
	return nil
}
