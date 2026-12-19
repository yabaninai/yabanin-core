package guardhooks

import (
	"errors"
	"regexp"
	"strings"
)

type pinnedVerifier struct {
	SignatureVerifier
	digests map[string]struct{}
}

var canonicalDigest = regexp.MustCompile("^[0-9a-f]{64}$")

// WithReplacementPins limits built-in replacements to reviewed VerifiedPack digests.
// Signature verification remains mandatory even when a digest matches.
func WithReplacementPins(verifier SignatureVerifier, raw string) (SignatureVerifier, error) {
	if raw == "" {
		return verifier, nil
	}
	if verifier == nil {
		return nil, errors.New("guard pack: replacement digests require a signature verifier")
	}
	digests := make(map[string]struct{})
	for digest := range strings.SplitSeq(raw, ",") {
		if !canonicalDigest.MatchString(digest) {
			return nil, errors.New("guard pack: expected lowercase SHA-256 replacement digest")
		}
		if _, seen := digests[digest]; seen {
			return nil, errors.New("guard pack: duplicate replacement digest")
		}
		digests[digest] = struct{}{}
	}
	return &pinnedVerifier{SignatureVerifier: verifier, digests: digests}, nil
}

// NewVerifierWithReplacementPins validates signer and digest settings together.
func NewVerifierWithReplacementPins(keysDir string, inlineKeys []string, raw string) (SignatureVerifier, bool, error) {
	verifier, configured, err := NewVerifierFromConfig(keysDir, inlineKeys)
	if err != nil {
		return nil, configured, err
	}
	pinned, err := WithReplacementPins(verifier, raw)
	return pinned, configured, err
}

type replacementRule struct {
	weightedRule
	ReplacesBuiltin string `json:"replaces_builtin"`
}

// Only the verified loader can authorize a detector to retire a built-in.
type inn12Replacement struct {
	VersionedDetector
	authorized bool
}

func (r *inn12Replacement) Detect(in Invocation) ([]Finding, error) {
	matches, err := r.VersionedDetector.Detect(in)
	if err != nil {
		return nil, err
	}
	for i := range matches {
		matches[i].Locale = "ru"
	}
	return matches, nil
}

func (*inn12Replacement) RequiresCompleteFindings() bool { return true }

func validReplacementID(m PackManifest) bool {
	return m.PackID == "ru" && weightedID.MatchString(m.PackVersion) && m.PackVersion != "." && m.PackVersion != ".."
}

func compileReplacement(data []byte, manifest PackManifest) ([]VersionedDetector, error) {
	var spec struct {
		Rules []replacementRule `json:"rules"`
	}
	if err := decodePreviewJSON(data, &spec); err != nil || len(spec.Rules) != 1 {
		return nil, errors.New("guard pack: expected one replacement rule")
	}
	if !validReplacementID(manifest) {
		return nil, errors.New("guard pack: invalid replacement pack identity")
	}
	rule := spec.Rules[0]
	if rule.ReplacesBuiltin != "ru:inn12" || rule.RuleID != "inn12" || rule.Category != CatINNSNILS || rule.Pattern != `\b[0-9]{12}\b` {
		return nil, errors.New("guard pack: incompatible replacement target")
	}
	detector, err := compileWeightedRule(manifest, rule.weightedRule)
	if err != nil {
		return nil, err
	}
	wrapped := &inn12Replacement{VersionedDetector: detector}
	return validatePackDetectors(manifest, []VersionedDetector{wrapped}, map[string]struct{}{rule.RuleID: {}})
}

func authorizeReplacement(detectors []VersionedDetector, verifier SignatureVerifier, digest string) {
	pins, ok := verifier.(*pinnedVerifier)
	if !ok || len(detectors) != 1 {
		return
	}
	if replacement, ok := detectors[0].(*inn12Replacement); ok {
		_, replacement.authorized = pins.digests[digest]
	}
}

var errUnapprovedReplacement = errors.New("guard pack: replacement requires a reviewed digest")

func replacementScope(detectors []VersionedDetector) (*inn12Replacement, error) {
	var replacement *inn12Replacement
	claims := 0
	for _, detector := range detectors {
		if detector == nil {
			return nil, errors.New("guardrails: nil detector")
		}
		if rule, ok := detector.(*inn12Replacement); ok {
			replacement = rule
		}
		if claimsINN12(detector.Identity()) {
			claims++
		}
	}
	if replacement != nil && claims != 1 {
		return nil, errors.New("guard pack: competing INN-12 rules")
	}
	return replacement, nil
}

func claimsINN12(id RuleVersion) bool {
	// Legacy labels concatenate unrestricted IDs with a colon.
	switch id.PackID + ":" + id.RuleID {
	case "ru:inn12", "ru:inn", "pack:ru:inn12", "core.guardrails:ru:inn", "core.guardrails:ru:inn12":
		return true
	}
	return false
}
