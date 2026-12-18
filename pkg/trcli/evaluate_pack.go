package trcli

import (
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/spf13/cobra"
)

const packPreviewMaxText = 1 << 20

var errPackPreview = errors.New("pack preview: invalid input or evaluation failed")

type packPreviewMatch struct {
	RuleID      string `json:"rule_id"`
	RuleVersion string `json:"rule_version"`
	Start       int    `json:"start_byte"`
	End         int    `json:"end_byte"`
}

type packPreviewReport struct {
	AtLimit     bool               `json:"at_finding_limit"`
	Offline     bool               `json:"offline"`
	Activated   bool               `json:"activated"`
	PackID      string             `json:"pack_id"`
	PackVersion string             `json:"pack_version"`
	Digest      string             `json:"digest"`
	KeyID       string             `json:"key_id,omitempty"`
	Matches     []packPreviewMatch `json:"matches"`
}

// previewDetector preserves the rule identity even when rule IDs have multiple versions.
type previewDetector struct {
	guardhooks.VersionedDetector
	index string
}

func (d previewDetector) RequiresCompleteFindings() bool {
	required, ok := d.VersionedDetector.(interface{ RequiresCompleteFindings() bool })
	return ok && required.RequiresCompleteFindings()
}

func (d previewDetector) Detect(in guardhooks.Invocation) ([]guardhooks.Finding, error) {
	findings, err := d.VersionedDetector.Detect(in)
	for i := range findings {
		findings[i].Detector = d.index
	}
	return findings, err
}

func evaluatePackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "pack", Short: "Preview a local detector pack offline (no activation)",
		Long: `Verify a local detector pack. By default, accept unsigned guardpacks.v1 and
guardpacks.v2-preview.1 packs.
By default --trusted-key verifies all supplied signatures with one key.
Replacement rules (guardpacks.v2-preview.2) always require --trusted-key.
Use --expected-digest to pin the current canonical payload digest.
Use --coverage with --trusted-key and --expected-digest to report the signed
scenario declarations for one pack. This mode reads no stdin and cannot be
combined with a previous pack. Declarations do not establish effectiveness.
Use --compare-coverage with --manifest, --previous-manifest, --trusted-key,
--expected-digest and --expected-previous-digest to compare signed declarations
without reading stdin. Both digests and versions must differ, and pack IDs must
match. --previous-trusted-key optionally specifies the previous publisher key.
Otherwise both signatures use --trusted-key. Each option may be supplied once.
With --previous-manifest, use --expected-previous-digest to pin the earlier
payload independently. Verification failure leaves stdin unread.
Preview a before-request text input from stdin without activating the pack.
Use at most 1 MiB of UTF-8 text.
The manifest must resolve inside the pack directory.
Pack and rule identifiers allow 1–128 ASCII letters, digits, dots, underscores
and hyphens. Only v1 allows colons. Matches use half-open byte offsets in
evaluator order. V1 reports up to 10,000 matches per pack. Weighted preview
fails without a report above 10,000 candidates per rule or 10,000 matches
across all rules. at_finding_limit is true at 10,000 reported matches, even
if there are no further matches.
With --previous-manifest, compare ordered matches
against another verified version of the same pack. Neither pack is activated.
When either version reaches the cap, comparison_at_limit is true and
matches_changed compares only the reported matches.`,
		SilenceUsage: true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return errPackPreview
			}
			return nil
		},
		RunE: runPackPreview,
	}
	cmd.Flags().StringArray("manifest", nil, "Pack manifest `PATH` whose directory is the pack root")
	cmd.Flags().BoolFunc("coverage", "Report signed scenario declarations without reading stdin", func(value string) error {
		if value != "true" || cmd.Flags().Changed("coverage") {
			return errPackPreview
		}
		return nil
	})
	cmd.Flags().BoolFunc("compare-coverage", "Compare two signed scenario declarations without reading stdin", func(value string) error {
		if value != "true" || cmd.Flags().Changed("compare-coverage") {
			return errPackPreview
		}
		return nil
	})
	cmd.Flags().StringArray("previous-manifest", nil, "Compare with a previous local pack manifest")
	cmd.Flags().StringArray("trusted-key", nil, "Require signatures verified by one `KEY_ID=HEX_OR_BASE64` Ed25519 public key")
	cmd.Flags().StringArray("previous-trusted-key", nil, "Coverage comparison only: verify the previous pack with `KEY_ID=HEX_OR_BASE64`")
	cmd.Flags().StringArray("expected-digest", nil, "Require the current pack to match the lowercase canonical digest `CURRENT_SHA256`")
	cmd.Flags().StringArray("expected-previous-digest", nil, "Require --previous-manifest to match the lowercase canonical digest `PREVIOUS_SHA256`")
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, _ error) error { return errPackPreview })
	return cmd
}

func readPreviewText(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, packPreviewMaxText+1))
	if err != nil || len(data) > packPreviewMaxText || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", errPackPreview
	}
	return string(data), nil
}

func previewSafeID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-:"
	for _, c := range s {
		if !strings.ContainsRune(alphabet, c) {
			return false
		}
	}
	return true
}

func previewEvaluator(detectors []guardhooks.VersionedDetector) (*guardhooks.Evaluator, []guardhooks.RuleVersion, error) {
	wrapped := make([]guardhooks.VersionedDetector, 0, len(detectors))
	ids := make([]guardhooks.RuleVersion, 0, len(detectors))
	for i, detector := range detectors {
		id := detector.Identity()
		if !previewSafeID(id.PackID) || !previewSafeID(id.PackVersion) || !previewSafeID(id.RuleID) || !previewSafeID(id.RuleVersion) {
			return nil, nil, errPackPreview
		}
		ids = append(ids, id)
		wrapped = append(wrapped, previewDetector{VersionedDetector: detector, index: strconv.Itoa(i)})
	}
	evaluator, err := guardhooks.NewEvaluator(wrapped...)
	return evaluator, ids, err
}

func previewMatches(findings []guardhooks.Finding, ids []guardhooks.RuleVersion) ([]packPreviewMatch, error) {
	matches := make([]packPreviewMatch, 0, len(findings))
	for _, finding := range findings {
		index, err := strconv.Atoi(finding.Detector)
		if err != nil || index < 0 || index >= len(ids) {
			return nil, errPackPreview
		}
		id := ids[index]
		matches = append(matches, packPreviewMatch{RuleID: id.RuleID, RuleVersion: id.RuleVersion, Start: finding.Start, End: finding.End})
	}
	return matches, nil
}

func runPackPreview(cmd *cobra.Command, _ []string) error {
	if cmd.Flags().Changed("compare-coverage") {
		return runPackCoverageCompare(cmd)
	}
	if cmd.Flags().Changed("previous-trusted-key") {
		return errPackPreview
	}
	coverage := cmd.Flags().Changed("coverage")
	if coverage && !validPackCoverageOptions(cmd) {
		return errPackPreview
	}
	current, previous, err := resolvePackPreview(cmd)
	if err != nil {
		return err
	}
	if coverage {
		return writePackCoverage(cmd, current)
	}
	text, err := readPreviewText(cmd.InOrStdin())
	if err != nil {
		return errPackPreview
	}
	report, err := current.evaluate(cmd, text)
	if err != nil {
		return err
	}
	return writePackPreview(cmd, report, previous, text)
}

func resolvePackPreview(cmd *cobra.Command) (*loadedPreview, *loadedPreview, error) {
	path, err := packPreviewManifestPath(cmd)
	if err != nil || path == "" {
		return nil, nil, errPackPreview
	}
	verifier, err := packPreviewVerifier(cmd)
	if err != nil {
		return nil, nil, err
	}
	digest, err := packPreviewOption(cmd, "expected-digest")
	if err != nil {
		return nil, nil, err
	}
	current, err := loadPackPreview(path, verifier)
	if err != nil {
		return nil, nil, err
	}
	if digest != "" && digest != current.meta.Digest {
		return nil, nil, errPackPreview
	}
	if !cmd.Flags().Changed("previous-manifest") && !cmd.Flags().Changed("expected-previous-digest") {
		return current, nil, nil
	}
	previous, err := previousPackPreview(cmd, current.meta.PackID, verifier)
	return current, previous, err
}

type loadedPreview struct {
	meta      packPreviewReport
	verified  guardhooks.VerifiedPack
	evaluator *guardhooks.Evaluator
	ids       []guardhooks.RuleVersion
}

func loadPackPreview(path string, verifier guardhooks.SignatureVerifier) (*loadedPreview, error) {
	pack, detectors, err := guardhooks.LoadDetectorPackPreview(path, verifier)
	if err != nil {
		return nil, errPackPreview
	}
	var keyID string
	if sig := pack.Manifest.Signature; sig != nil {
		keyID = sig.KeyID
	}
	evaluator, ids, err := previewEvaluator(detectors)
	if err != nil {
		return nil, errPackPreview
	}
	return &loadedPreview{
		meta:      packPreviewReport{Offline: true, PackID: pack.Manifest.PackID, PackVersion: pack.Manifest.PackVersion, Digest: pack.Digest, KeyID: keyID},
		verified:  pack,
		evaluator: evaluator, ids: ids,
	}, nil
}

func (p *loadedPreview) evaluate(cmd *cobra.Command, text string) (packPreviewReport, error) {
	result, err := p.evaluator.Evaluate(guardhooks.Invocation{
		Context: cmd.Context(), Version: guardhooks.RuntimeVersion,
		Phase: guardhooks.PhaseBefore, Kind: guardhooks.ContentText, Text: text,
	})
	if err != nil {
		return packPreviewReport{}, errPackPreview
	}
	matches, err := previewMatches(result.Findings, p.ids)
	if err != nil {
		return packPreviewReport{}, errPackPreview
	}
	report := p.meta
	report.Matches = matches
	report.AtLimit = len(matches) == guardhooks.MaxFindingsPerDetection
	return report, nil
}
