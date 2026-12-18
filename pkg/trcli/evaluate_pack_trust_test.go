package trcli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type trustPreviewReport struct {
	KeyID   string             `json:"key_id"`
	Digest  string             `json:"digest"`
	Matches []packPreviewMatch `json:"matches"`
}

type trustPreviewComparison struct {
	trustPreviewReport
	Previous trustPreviewReport `json:"previous"`
}

func trustKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return public, private
}

func signTrustFixture(t *testing.T, path, id string, key ed25519.PrivateKey) {
	t.Helper()
	manifest, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, manifest))
	signed := strings.TrimSuffix(string(manifest), "}") + fmt.Sprintf(`,"signature":{"version":"guardpack-sig.v1","key_id":%q,"algorithm":"ed25519","value":%q}}`, id, signature)
	writePreviewTestFile(t, path, signed)
}

func assertTrustDenied(t *testing.T, args ...string) {
	t.Helper()
	assertPackPreviewRejected(t, "confidential input", args...)
	cmd := evaluatePackCmd()
	in := new(unexpectedPackInput)
	var output, errors bytes.Buffer
	cmd.SetIn(in)
	cmd.SetOut(&output)
	cmd.SetErr(&errors)
	cmd.SetArgs(args)
	err := cmd.Execute()
	if err == nil || in.read || output.Len() != 0 {
		t.Fatalf("denial read stdin or wrote output: read=%t out=%q err=%v", in.read, output.String(), err)
	}
	for _, arg := range args {
		if !strings.HasPrefix(arg, "--") && strings.Contains(errors.String()+err.Error(), arg) {
			t.Fatal("denial leaked an argument")
		}
	}
}

func TestEvaluatePackTrustedComparison(t *testing.T) {
	public, private := trustKey(t)
	current, digest := writePreviewFixture(t)
	payload := `{"detectors":[{"rule_id":"a-rule","rule_version":"3","category":"secret","pattern":"TOKEN_[0-9]+"}]}`
	previous, previousDigest := writeCompareFixture(t, "example.pack", "0.9", payload)
	signTrustFixture(t, current, "signer", private)
	signTrustFixture(t, previous, "signer", private)
	for _, encoded := range []string{hex.EncodeToString(public), base64.StdEncoding.EncodeToString(public)} {
		out, stderr, err := executePackPreview("é TOKEN_42 SECRET_ALPHA TOKEN_9", "--manifest", current, "--previous-manifest", previous, "--trusted-key", "signer="+encoded, "--expected-digest", digest)
		if err != nil {
			t.Fatalf("trusted comparison: %v; stderr %s", err, stderr)
		}
		var got trustPreviewComparison
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		want := trustPreviewComparison{
			trustPreviewReport: trustPreviewReport{KeyID: "signer", Digest: digest, Matches: []packPreviewMatch{
				{RuleID: "a-rule", RuleVersion: "1", Start: 3, End: 11},
				{RuleID: "a-rule", RuleVersion: "1", Start: 25, End: 32},
				{RuleID: "z-rule", RuleVersion: "2", Start: 12, End: 24},
			}},
			Previous: trustPreviewReport{KeyID: "signer", Digest: previousDigest, Matches: []packPreviewMatch{
				{RuleID: "a-rule", RuleVersion: "3", Start: 3, End: 11},
				{RuleID: "a-rule", RuleVersion: "3", Start: 25, End: 32},
			}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("comparison = %#v, want %#v", got, want)
		}
	}
}

func TestEvaluatePackExpectedDigestAndSingleSigner(t *testing.T) {
	public, private := trustKey(t)
	path, digest := writePreviewFixture(t)
	out, stderr, err := executePackPreview("TOKEN_42", "--manifest", path, "--expected-digest", digest)
	if err != nil {
		t.Fatalf("unsigned digest: %v; stderr %s", err, stderr)
	}
	var unsigned map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &unsigned); err != nil {
		t.Fatal(err)
	}
	if _, ok := unsigned["key_id"]; ok {
		t.Fatal("unsigned report contains a signer")
	}
	signTrustFixture(t, path, "signer", private)
	out, stderr, err = executePackPreview("TOKEN_42", "--manifest", path, "--trusted-key", "signer="+hex.EncodeToString(public), "--expected-digest", digest)
	if err != nil {
		t.Fatalf("signed preview: %v; stderr %s", err, stderr)
	}
	var signed trustPreviewReport
	if err := json.Unmarshal([]byte(out), &signed); err != nil {
		t.Fatal(err)
	}
	want := trustPreviewReport{KeyID: "signer", Digest: digest, Matches: []packPreviewMatch{{RuleID: "a-rule", RuleVersion: "1", Start: 0, End: 8}}}
	if !reflect.DeepEqual(signed, want) {
		t.Fatalf("signed report = %#v, want %#v", signed, want)
	}
}

func TestEvaluatePackTrustDenials(t *testing.T) {
	public, private := trustKey(t)
	otherPublic, otherPrivate := trustKey(t)
	current, digest := writePreviewFixture(t)
	previous, previousDigest := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
	unsigned, _ := writePreviewFixture(t)
	other, _ := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
	signTrustFixture(t, current, "signer", private)
	signTrustFixture(t, previous, "signer", private)
	signTrustFixture(t, other, "other", otherPrivate)
	key := "signer=" + hex.EncodeToString(public)
	wrongKey := "signer=" + hex.EncodeToString(otherPublic)
	base := []string{"--manifest", current, "--previous-manifest", previous}
	for name, args := range map[string][]string{
		"missing key":       {"--manifest", current},
		"wrong key":         {"--manifest", current, "--trusted-key", wrongKey},
		"unknown signer":    {"--manifest", current, "--trusted-key", "other=" + hex.EncodeToString(public)},
		"unsigned current":  {"--manifest", unsigned, "--previous-manifest", previous, "--trusted-key", key},
		"unsigned previous": {"--manifest", current, "--previous-manifest", unsigned, "--trusted-key", key},
		"different signer":  {"--manifest", current, "--previous-manifest", other, "--trusted-key", key},
		"empty trust":       {"--manifest", current, "--trusted-key="},
		"repeated trust":    {"--manifest", current, "--trusted-key", key, "--trusted-key", key},
		"empty digest":      {"--manifest", current, "--trusted-key", key, "--expected-digest="},
		"repeated digest":   {"--manifest", current, "--trusted-key", key, "--expected-digest", digest, "--expected-digest", digest},
		"uppercase digest":  {"--manifest", current, "--trusted-key", key, "--expected-digest", strings.ToUpper(digest)},
		"previous digest":   append(append([]string{}, base...), "--trusted-key", key, "--expected-digest", previousDigest),
		"invalid digest":    {"--manifest", current, "--trusted-key", key, "--expected-digest", "not-a-digest"},
	} {
		t.Run(name, func(t *testing.T) { assertTrustDenied(t, args...) })
	}
}

func TestEvaluatePackTrustTampering(t *testing.T) {
	public, private := trustKey(t)
	key := "signer=" + hex.EncodeToString(public)
	for _, side := range []string{"current", "previous"} {
		t.Run(side, func(t *testing.T) {
			current, _ := writePreviewFixture(t)
			previous, _ := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
			signTrustFixture(t, current, "signer", private)
			signTrustFixture(t, previous, "signer", private)
			path := current
			if side == "previous" {
				path = previous
			}
			data, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatal(err)
			}
			writePreviewTestFile(t, path, strings.Replace(string(data), "example.pack", "tampered.pack", 1))
			assertTrustDenied(t, "--manifest", current, "--previous-manifest", previous, "--trusted-key", key)
		})
	}
}

func TestEvaluatePackSignedINN12Replacement(t *testing.T) {
	const digest = "752c16dcf4264a158c35f54781f083acf26c17c37e81a43d105952c2fd6730ae"
	raw, err := os.ReadFile("../guardhooks/testdata/weighted/ru/detector.json")
	if err != nil {
		t.Fatal(err)
	}
	rules := strings.Replace(string(raw), `"rule_id":`, `"replaces_builtin":"ru:inn12","rule_id":`, 1)
	path, _ := writePreviewPack(t, "guardpacks.v2-preview.2", "ru", "2", rules)
	public, private := trustKey(t)
	key := "publisher=" + hex.EncodeToString(public)
	assertTrustDenied(t, "--manifest", path, "--expected-digest", digest)
	signTrustFixture(t, path, "publisher", private)

	const corrected, legacyOnly = "500100732259", "500100732217"
	out, stderr, err := executePackPreview("ИНН "+corrected+" "+legacyOnly,
		"--manifest", path, "--trusted-key", key, "--expected-digest", digest)
	if err != nil || stderr != "" || strings.Contains(out, corrected) || strings.Contains(out, legacyOnly) {
		t.Fatal("signed INN12 preview failed or exposed the input")
	}
	require.JSONEq(t, `{
		"offline":true, "activated":false, "at_finding_limit":false,
		"pack_id":"ru", "pack_version":"2", "key_id":"publisher", "digest":"`+digest+`",
		"matches":[{"rule_id":"inn12","rule_version":"1","start_byte":7,"end_byte":19}]
	}`, out)

	other, _ := trustKey(t)
	assertTrustDenied(t, "--manifest", path)
	assertTrustDenied(t, "--manifest", path, "--trusted-key", "publisher="+hex.EncodeToString(other))
	assertTrustDenied(t, "--manifest", path, "--trusted-key", key, "--expected-digest", strings.Repeat("0", 64))
	writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), rules+" ")
	assertTrustDenied(t, "--manifest", path, "--trusted-key", key, "--expected-digest", digest)
}
