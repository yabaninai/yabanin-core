package trcli

import (
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const previousDigestPayload = `{"detectors":[{"rule_id":"a-rule","rule_version":"3","category":"secret","pattern":"TOKEN_[0-9]+"}]}`

func TestEvaluatePackPreviousDigest(t *testing.T) {
	current, currentDigest := writePreviewFixture(t)
	previous, previousDigest := writeCompareFixture(t, "example.pack", "0.9", previousDigestPayload)
	want := packPreviewComparison{
		packPreviewReport: packPreviewReport{
			Offline: true, PackID: "example.pack", PackVersion: "1.0", Digest: currentDigest,
			Matches: []packPreviewMatch{{RuleID: "a-rule", RuleVersion: "1", Start: 0, End: 8}},
		},
		Previous: packPreviewReport{
			Offline: true, PackID: "example.pack", PackVersion: "0.9", Digest: previousDigest,
			Matches: []packPreviewMatch{{RuleID: "a-rule", RuleVersion: "3", Start: 0, End: 8}},
		},
		MatchesChanged: true,
	}
	for _, tc := range []struct {
		name string
		pins []string
	}{
		{"no pins", nil},
		{"current pin only", []string{"--expected-digest", currentDigest}},
		{"previous pin only", []string{"--expected-previous-digest", previousDigest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--manifest", current, "--previous-manifest", previous}
			assertPreviousDigestComparison(t, want, append(args, tc.pins...)...)
		})
	}
	t.Run("denials", func(t *testing.T) {
		assertPreviousDigestDenials(t, current, previous, currentDigest, previousDigest)
	})
	t.Run("signed comparison and stale pin", func(t *testing.T) {
		assertSignedPreviousDigest(t, current, previous, want)
	})
}

func assertPreviousDigestDenials(t *testing.T, current, previous, currentDigest, previousDigest string) {
	t.Helper()
	currentPin := "--expected-digest=" + currentDigest
	previousPin := "--expected-previous-digest=" + previousDigest
	wrongCurrentPin := "--expected-digest=" + previousDigest
	wrongPreviousPin := "--expected-previous-digest=" + currentDigest
	t.Run("orphaned previous pin", func(t *testing.T) {
		assertTrustDenied(t, "--manifest", current, currentPin, previousPin)
	})
	for _, tc := range []struct {
		name string
		pins []string
	}{
		{"repeated current pin", []string{currentPin, currentPin, previousPin}},
		{"repeated previous pin", []string{currentPin, previousPin, previousPin}},
		{"current pin mismatch alone", []string{wrongCurrentPin}},
		{"previous pin mismatch alone", []string{wrongPreviousPin}},
		{"current pin mismatch with both pins", []string{wrongCurrentPin, previousPin}},
		{"previous pin mismatch with both pins", []string{currentPin, wrongPreviousPin}},
		{"reversed pins", []string{wrongCurrentPin, wrongPreviousPin}},
		{"empty previous pin", []string{"--expected-previous-digest="}},
		{"uppercase previous pin", []string{"--expected-previous-digest=" + strings.ToUpper(previousDigest)}},
		{"truncated previous pin", []string{"--expected-previous-digest=" + previousDigest[:63]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--manifest", current, "--previous-manifest", previous}
			assertTrustDenied(t, append(args, tc.pins...)...)
		})
	}
}

func assertSignedPreviousDigest(t *testing.T, current, previous string, want packPreviewComparison) {
	t.Helper()
	public, private := trustKey(t)
	const signer = "signer"
	signTrustFixture(t, current, signer, private)
	signTrustFixture(t, previous, signer, private)
	want.KeyID = signer
	want.Previous.KeyID = signer
	base := []string{"--manifest", current, "--trusted-key", signer + "=" + hex.EncodeToString(public), "--expected-digest", want.Digest}
	assertPreviousDigestComparison(t, want,
		append(base, "--previous-manifest", previous, "--expected-previous-digest", want.Previous.Digest)...)

	updatedPayload := strings.Replace(previousDigestPayload, "TOKEN_[0-9]+", "TOKEN", 1)
	updated, updatedDigest := writeCompareFixture(t, want.Previous.PackID, want.Previous.PackVersion, updatedPayload)
	signTrustFixture(t, updated, signer, private)
	updatedArgs := append(base, "--previous-manifest", updated)
	assertTrustDenied(t, append(updatedArgs, "--expected-previous-digest", want.Previous.Digest)...)

	want.Previous.Digest = updatedDigest
	want.Previous.Matches = []packPreviewMatch{{RuleID: "a-rule", RuleVersion: "3", Start: 0, End: 5}}
	assertPreviousDigestComparison(t, want, append(updatedArgs, "--expected-previous-digest", updatedDigest)...)
}

func assertPreviousDigestComparison(t *testing.T, want packPreviewComparison, args ...string) {
	t.Helper()
	out, stderr, err := executePackPreview("TOKEN_42", args...)
	if err != nil {
		t.Fatalf("comparison failed: %v; stderr %s", err, stderr)
	}
	var got packPreviewComparison
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("comparison = %#v, want %#v", got, want)
	}
}
