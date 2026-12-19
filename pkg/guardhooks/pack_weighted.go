package guardhooks

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/reireirei/yabanin/pkg/guardhooks/internal/digitcheck"
)

type weightedRule struct {
	RegexDetectorSpec
	Steps []digitcheck.Step `json:"weighted_digits"`
}

var weightedID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

func decodePreviewJSON(data []byte, dst any) error {
	// JSON null would otherwise decode to a valid zero in a mixed weight array.
	dec := jsontext.NewDecoder(bytes.NewReader(data))
	for {
		token, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || token.Kind() == 'n' {
			return errors.New("invalid preview JSON")
		}
	}
	return jsonv2.Unmarshal(data, dst, jsonv2.RejectUnknownMembers(true))
}

func decodeWeightedRules(data []byte) ([]weightedRule, error) {
	var file struct {
		Rules []weightedRule `json:"rules"`
	}
	if err := decodePreviewJSON(data, &file); err != nil {
		return nil, errors.New("invalid weighted detector fields")
	}
	if len(file.Rules) == 0 || len(file.Rules) > MaxDetectorsPerPack {
		return nil, fmt.Errorf("weighted pack requires 1 to %d rules", MaxDetectorsPerPack)
	}
	return file.Rules, nil
}

func compileWeightedRules(data []byte, manifest PackManifest) ([]VersionedDetector, error) {
	if !weightedID.MatchString(manifest.PackID) || !weightedID.MatchString(manifest.PackVersion) || !ValidDurablePackID(manifest.PackID) {
		return nil, errors.New("invalid weighted pack identity")
	}
	rules, err := decodeWeightedRules(data)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]struct{}, len(rules))
	detectors := make([]VersionedDetector, 0, len(rules))
	for _, rule := range rules {
		if _, duplicate := ids[rule.RuleID]; duplicate {
			return nil, errors.New("duplicate weighted rule ID")
		}
		detector, err := compileWeightedRule(manifest, rule)
		if err != nil {
			return nil, err
		}
		ids[rule.RuleID] = struct{}{}
		detectors = append(detectors, detector)
	}
	return validatePackDetectors(manifest, detectors, ids)
}

func compileWeightedRule(manifest PackManifest, rule weightedRule) (VersionedDetector, error) {
	if !weightedID.MatchString(rule.RuleID) || !weightedID.MatchString(rule.RuleVersion) {
		return nil, errors.New("invalid weighted rule identity")
	}
	if _, known := redactions[rule.Category]; !known || rule.Category == CatCredential {
		return nil, errors.New("weighted rule requires a category with span redaction")
	}
	check, err := digitcheck.Compile(rule.Steps)
	if err != nil {
		return nil, err
	}
	// Non-overlapping regex matches must not let a failed prefix hide a valid suffix.
	width := len(rule.Steps[0].Weights) + len(rule.Steps)
	if rule.Pattern != fmt.Sprintf(`\b[0-9]{%d}\b`, width) {
		return nil, errors.New("weighted pattern must match a whole numeric word of the declared width")
	}
	detector, err := compilePackRule(manifest, rule.RegexDetectorSpec)
	if err != nil {
		return nil, err
	}
	detector.check = &check
	return detector, nil
}
