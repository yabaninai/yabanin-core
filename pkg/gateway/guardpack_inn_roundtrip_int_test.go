package cli

import (
	"crypto/ed25519"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

const (
	innLegacyOnly    = "500100732217"
	innCorrectedOnly = "500100732259"
	innMutated       = "500100732258"
	innTen           = "7707083893"
	innSample        = "Ω " + innLegacyOnly + " / " + innCorrectedOnly + " / " + innMutated
	innPrompt        = innSample + " / " + innTen
	innLegacyMask    = "Ω [REDACTED_ID] / " + innCorrectedOnly + " / " + innMutated + " / [REDACTED_ID]"
	innCorrectedMask = "Ω " + innLegacyOnly + " / [REDACTED_ID] / " + innMutated + " / [REDACTED_ID]"
)

func signINNRevision(t *testing.T, root string, key ed25519.PrivateKey, version string) signedStandPack {
	t.Helper()
	data, err := os.ReadFile("../guardhooks/testdata/weighted/ru/detector.json")
	require.NoError(t, err)
	var file struct {
		Rules []map[string]json.RawMessage `json:"rules"`
	}
	require.NoError(t, json.Unmarshal(data, &file))
	require.Len(t, file.Rules, 1)
	rule := file.Rules[0]
	rule["replaces_builtin"] = json.RawMessage(`"ru:inn12"`)
	switch version {
	case "1":
		// Keep the displaced coefficients solely as a signed rollback target.
		rule["weighted_digits"] = json.RawMessage(`[
			{"weights":[2,4,10,3,5,9,4,6,8,7],"modulus":11,"remainder":10},
			{"weights":[7,2,4,10,3,5,9,4,6,8,2],"modulus":11,"remainder":10}
		]`)
	case "2":
		rule["rule_version"] = json.RawMessage(`"2"`)
	default:
		t.Fatal("unknown INN fixture revision")
	}
	rules, err := json.Marshal(file)
	require.NoError(t, err)
	manifest := guardhooks.PackManifest{
		SchemaVersion: guardhooks.ReplacementPackManifestVersion, RuntimeAPI: guardhooks.RuntimeVersion,
		PackID: "ru", PackVersion: version,
	}
	return signStandPack(t, filepath.Join(root, "ru", "versions", version), key, manifest, rules)
}

func (s *inventoryStand) reviewINN(t *testing.T, pack signedStandPack, start, end int) {
	t.Helper()
	var review struct {
		Manifest  string `json:"manifest_sha256"`
		Digest    string `json:"digest"`
		Version   string `json:"pack_version"`
		Detectors int    `json:"detectors"`
	}
	body := fmt.Sprintf(`{"pack_id":"ru","version":%q}`, pack.version)
	require.NoError(t, json.Unmarshal(s.post(t, "validate", body, http.StatusOK), &review))
	require.Equal(t, pack.version, review.Version)
	require.Equal(t, pack.manifestHash, review.Manifest)
	require.Equal(t, pack.digest, review.Digest)
	require.Equal(t, 1, review.Detectors)

	var simulation struct {
		Manifest   string   `json:"manifest_sha256"`
		Digest     string   `json:"digest"`
		Categories []string `json:"categories"`
		Total      int      `json:"total_findings"`
		Findings   []struct {
			Detector string `json:"detector"`
			Start    int    `json:"start"`
			End      int    `json:"end"`
		} `json:"findings"`
	}
	body = fmt.Sprintf(`{"pack_id":"ru","version":%q,"sample":%q}`, pack.version, innSample)
	raw := jsontext.Value(s.post(t, "simulate", body, http.StatusOK))
	require.NoError(t, raw.Canonicalize())
	for _, code := range []string{innLegacyOnly, innCorrectedOnly, innMutated} {
		if strings.Contains(string(raw), code) {
			t.Fatal("simulation echoed a raw identifier")
		}
	}
	require.NoError(t, json.Unmarshal(raw, &simulation))
	require.Equal(t, pack.manifestHash, simulation.Manifest)
	require.Equal(t, pack.digest, simulation.Digest)
	require.Equal(t, []string{"innsnils"}, simulation.Categories)
	require.Equal(t, 1, simulation.Total)
	require.Len(t, simulation.Findings, 1)
	hit := simulation.Findings[0]
	require.Equal(t, "pack:ru:inn12", hit.Detector)
	require.Equal(t, start, hit.Start)
	require.Equal(t, end, hit.End)
	require.Empty(t, s.durable.Lifecycle.StagedVersion())
}

func innActivation(pack signedStandPack, revision int) string {
	return fmt.Sprintf(`{"pack_id":"ru","version":%q,"expected_revision":%d,"expected_manifest_sha256":%q}`, pack.version, revision, pack.manifestHash)
}

func (s *inventoryStand) checkINN(t *testing.T, want guardhooks.PackRevision, masked string) policystore.GuardPackState {
	t.Helper()
	return s.checkEgress(t, want, innPrompt, masked, innLegacyOnly, innCorrectedOnly, innTen)
}

func TestSignedINN12Replacement_Integration(t *testing.T) {
	pool, root := startupPolicyPool(t), t.TempDir()
	key, public := signingKeyFixture(t)
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{weightedKeyID: public})
	require.NoError(t, err)
	first := signINNRevision(t, root, key, "1")
	second := signINNRevision(t, root, key, "2")
	pinned, err := guardhooks.WithReplacementPins(verifier, first.digest+","+second.digest)
	require.NoError(t, err)
	stand := startInventoryStand(t, pool, root, pinned)
	builtin := guardhooks.PackRevision{Version: "core"}
	stand.checkEgress(t, builtin, innLegacyOnly, "[REDACTED_ID]", innLegacyOnly)
	stand.checkEgress(t, builtin, innCorrectedOnly, innCorrectedOnly)
	stand.reviewINN(t, first, 3, 15)
	stand.post(t, "activate", innActivation(first, 0), http.StatusOK)
	one := guardhooks.PackRevision{Version: "ru@1", Revision: 1, ManifestSHA256: first.manifestHash}
	prior := stand.checkINN(t, one, innLegacyMask)

	// A correct signature and matching envelope hash do not approve a replacement.
	wrongPin, err := guardhooks.WithReplacementPins(verifier, first.digest+","+second.manifestHash)
	require.NoError(t, err)
	restricted := startInventoryStand(t, pool, root, wrongPin)
	restricted.post(t, "validate", `{"pack_id":"ru","version":"2"}`, http.StatusConflict)
	restricted.post(t, "simulate", fmt.Sprintf(`{"pack_id":"ru","version":"2","sample":%q}`, innSample), http.StatusConflict)
	restricted.post(t, "activate", innActivation(second, 1), http.StatusConflict)
	require.Empty(t, restricted.durable.Lifecycle.StagedVersion())
	require.Equal(t, prior, restricted.checkINN(t, one, innLegacyMask))

	stand.reviewINN(t, second, 18, 30)
	require.Equal(t, prior, stand.checkINN(t, one, innLegacyMask))
	stand.post(t, "activate", innActivation(second, 1), http.StatusOK)
	two := guardhooks.PackRevision{Version: "ru@2", Revision: 2, ManifestSHA256: second.manifestHash}
	active := stand.checkINN(t, two, innCorrectedMask)
	stand.checkEgress(t, two, innCorrectedOnly, "[REDACTED_ID]", innCorrectedOnly)
	stand.checkEgress(t, two, innLegacyOnly, innLegacyOnly)
	require.Equal(t, one.Version, active.PreviousVersion)
	require.Equal(t, first.manifestHash, active.PreviousManifestSHA256)

	restarted := startInventoryStand(t, pool, root, pinned)
	require.Equal(t, active, restarted.checkINN(t, two, innCorrectedMask))
	restarted.post(t, "rollback", `{"expected_revision":2}`, http.StatusOK)
	back := guardhooks.PackRevision{Version: "ru@1", Revision: 3, ManifestSHA256: first.manifestHash}
	restored := restarted.checkINN(t, back, innLegacyMask)
	require.Equal(t, two.Version, restored.PreviousVersion)
	require.Equal(t, second.manifestHash, restored.PreviousManifestSHA256)
	require.Equal(t, restored, startInventoryStand(t, pool, root, pinned).checkINN(t, back, innLegacyMask))
}
