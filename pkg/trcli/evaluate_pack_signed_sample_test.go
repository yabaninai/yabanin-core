package trcli

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func signedSamplePair(t *testing.T, currentRules, previousRules string) (coverageCompareTestPack, coverageCompareTestPack, []string) {
	t.Helper()
	public, private := trustKey(t)
	currentPath, currentDigest := writeCompareFixture(t, "example.pack", "2", currentRules)
	previousPath, previousDigest := writeCompareFixture(t, "example.pack", "1", previousRules)
	signTrustFixture(t, currentPath, "publisher", private)
	signTrustFixture(t, previousPath, "publisher", private)
	current := coverageCompareTestPack{currentPath, currentDigest}
	previous := coverageCompareTestPack{previousPath, previousDigest}
	args := coverageCompareTestArgs(current, previous, "publisher="+hex.EncodeToString(public))
	args[0] = "--compare-sample"
	return current, previous, args
}

func assertSignedSampleJSON(t *testing.T, input, want string, args ...string) {
	t.Helper()
	out, stderr, err := executePackPreview(input, args...)
	if err != nil || stderr != "" {
		t.Fatalf("sample comparison: err=%v stderr=%q", err, stderr)
	}
	assertCoverageJSON(t, []byte(out), want)
	if strings.Contains(out+stderr, input) && input != "" {
		t.Fatal("sample leaked in output")
	}
}

func TestEvaluatePackSignedSampleRotatedKey(t *testing.T) {
	previousRules := `{"detectors":[{"rule_id":"a-rule","rule_version":"3","category":"secret","pattern":"TOKEN_[0-9]+"}]}`
	current, _, args := signedSamplePair(t, previewFixture, previousRules)
	public, private := trustKey(t)
	path, digest := writeCompareFixture(t, "example.pack", "1", previousRules)
	signTrustFixture(t, path, "earlier", private)
	args[3], args[4] = "--previous-manifest="+path, "--expected-previous-digest="+digest
	assertCoverageDenied(t, args...)
	other, _ := trustKey(t)
	assertCoverageDenied(t, append(slices.Clone(args), "--previous-trusted-key=earlier="+hex.EncodeToString(other))...)
	args = append(args, "--previous-trusted-key=earlier="+hex.EncodeToString(public))
	want := fmt.Sprintf(`{
  "current": {
    "pack_id": "example.pack",
    "pack_version": "2",
    "key_id": "publisher",
    "digest": %q,
    "at_finding_limit": false,
    "matches": [
      {
        "rule_id": "a-rule",
        "rule_version": "1",
        "start_byte": 3,
        "end_byte": 10
      },
      {
        "rule_id": "z-rule",
        "rule_version": "2",
        "start_byte": 11,
        "end_byte": 23
      }
    ]
  },
  "previous": {
    "pack_id": "example.pack",
    "pack_version": "1",
    "key_id": "earlier",
    "digest": %q,
    "at_finding_limit": false,
    "matches": [
      {
        "rule_id": "a-rule",
        "rule_version": "3",
        "start_byte": 3,
        "end_byte": 10
      }
    ]
  },
  "matches_changed": true,
  "comparison_at_limit": false
}`, current.digest, digest)
	assertSignedSampleJSON(t, "é TOKEN_9 SECRET_ALPHA", want, args...)
}

func TestEvaluatePackSignedSampleUnchanged(t *testing.T) {
	current, previous, args := signedSamplePair(t, previewFixture, previewFixture)
	for _, tc := range []struct{ input, matches string }{
		{"ordinary text", `[]`},
		{" \t\n ", `[]`},
		{" TOKEN_9 ", `[{"rule_id":"a-rule","rule_version":"1","start_byte":1,"end_byte":8}]`},
		{strings.Repeat("x", 16384), `[]`},
	} {
		t.Run(fmt.Sprintf("bytes-%d", len(tc.input)), func(t *testing.T) {
			want := fmt.Sprintf(`{
  "current": {
    "pack_id": "example.pack",
    "pack_version": "2",
    "key_id": "publisher",
    "digest": %q,
    "at_finding_limit": false,
    "matches": %s
  },
  "previous": {
    "pack_id": "example.pack",
    "pack_version": "1",
    "key_id": "publisher",
    "digest": %q,
    "at_finding_limit": false,
    "matches": %s
  },
  "matches_changed": false,
  "comparison_at_limit": false
}`, current.digest, tc.matches, previous.digest, tc.matches)
			assertSignedSampleJSON(t, tc.input, want, args...)
		})
	}
}

func TestEvaluatePackSignedSamplePreservesUnicodeBytes(t *testing.T) {
	const rules = `{"detectors":[{"rule_id":"marker","rule_version":"1","category":"secret","pattern":"TOKEN_9"}]}`
	const decomposed = "e\u0301 TOKEN_9"
	current, previous, args := signedSamplePair(t, rules, rules)
	const side = `{"pack_id":"example.pack","pack_version":%q,"key_id":"publisher","digest":%q,"at_finding_limit":false,"matches":[%s]}`
	for _, tc := range []struct {
		name, input string
		start, end  int
	}{
		{"decomposed", decomposed, 4, 11},
		{"precomposed", "\u00e9 TOKEN_9", 3, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match := fmt.Sprintf(`{"rule_id":"marker","rule_version":"1","start_byte":%d,"end_byte":%d}`, tc.start, tc.end)
			want := fmt.Sprintf(`{"current":%s,"previous":%s,"matches_changed":false,"comparison_at_limit":false}`,
				fmt.Sprintf(side, "2", current.digest, match), fmt.Sprintf(side, "1", previous.digest, match))
			assertSignedSampleJSON(t, tc.input, want, args...)
		})
	}
	t.Run("wrong previous pin", func(t *testing.T) {
		wrongPin := slices.Clone(args)
		wrongPin[4] = "--expected-previous-digest=" + current.digest
		assertPackPreviewRejected(t, decomposed, wrongPin...)
	})
}

func TestEvaluatePackSignedSampleInvalidInput(t *testing.T) {
	_, _, args := signedSamplePair(t, previewFixture, previewFixture)
	for name, input := range map[string]string{"empty": "", "nul": "a\x00b", "utf8": string([]byte{0xff}), "oversize": strings.Repeat("x", 16385)} {
		t.Run(name, func(t *testing.T) { assertPackPreviewRejected(t, input, args...) })
	}
}

func TestEvaluatePackSignedSampleOptions(t *testing.T) {
	_, _, base := signedSamplePair(t, previewFixture, previewFixture)
	args := append(slices.Clone(base), "--previous-trusted-key="+strings.TrimPrefix(base[5], "--trusted-key="))
	for i, arg := range args {
		option, _, _ := strings.Cut(arg, "=")
		t.Run("duplicate "+option, func(t *testing.T) { assertCoverageDenied(t, append(slices.Clone(args), arg)...) })
		if option != "--previous-trusted-key" && option != "--compare-sample" {
			t.Run("missing "+option, func(t *testing.T) { assertCoverageDenied(t, slices.Delete(slices.Clone(args), i, i+1)...) })
		}
	}
	for _, flag := range []string{"--coverage", "--compare-coverage", "--preview-stdin", "--import-dir=unused", "--base-url=https://unused.invalid", "extra"} {
		t.Run(flag, func(t *testing.T) { assertCoverageDenied(t, append(slices.Clone(base), flag)...) })
	}
	for _, flag := range []string{"--compare-sample=", "--compare-sample=false"} {
		t.Run(flag, func(t *testing.T) { assertCoverageDenied(t, append([]string{flag}, base[1:]...)...) })
	}
}

func TestEvaluatePackSignedSampleVerification(t *testing.T) {
	current, previous, args := signedSamplePair(t, previewFixture, previewFixture)
	unsigned, unsignedDigest := writeCompareFixture(t, "example.pack", "1", previewFixture)
	unsignedCurrent, unsignedCurrentDigest := writeCompareFixture(t, "example.pack", "2", previewFixture)
	wrongPin := strings.Repeat("0", 64)
	for name, replacement := range map[string]struct {
		index int
		value string
	}{
		"current pin":       {2, "--expected-digest=" + wrongPin},
		"previous pin":      {4, "--expected-previous-digest=" + wrongPin},
		"unsigned previous": {3, "--previous-manifest=" + unsigned},
		"unsigned current":  {1, "--manifest=" + unsignedCurrent},
		"wrong current key": {5, "--trusted-key=publisher=" + strings.Repeat("00", 32)},
	} {
		t.Run(name, func(t *testing.T) {
			modified := slices.Clone(args)
			modified[replacement.index] = replacement.value
			if name == "unsigned previous" {
				modified[4] = "--expected-previous-digest=" + unsignedDigest
			}
			if name == "unsigned current" {
				modified[2] = "--expected-digest=" + unsignedCurrentDigest
			}
			assertCoverageDenied(t, modified...)
		})
	}
	for _, path := range []string{current.path, previous.path} {
		t.Run(path, func(t *testing.T) {
			writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), previewFixture+" ")
			assertCoverageDenied(t, args...)
			writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), previewFixture)
		})
	}
}

func TestEvaluatePackSignedSampleInvalidDetector(t *testing.T) {
	_, _, args := signedSamplePair(t, previewFixture, previewFixture)
	public, private := trustKey(t)
	broken := strings.Replace(previewFixture, "TOKEN_[0-9]+", "[", 1)
	path, digest := writeCompareFixture(t, "example.pack", "1", broken)
	signTrustFixture(t, path, "previous", private)
	args[3], args[4] = "--previous-manifest="+path, "--expected-previous-digest="+digest
	args = append(args, "--previous-trusted-key=previous="+hex.EncodeToString(public))
	assertCoverageDenied(t, args...)
}

func TestEvaluatePackSignedSampleIdentity(t *testing.T) {
	current, _, args := signedSamplePair(t, previewFixture, previewFixture)
	for _, tc := range []struct{ name, id, version string }{
		{"different ID", "other.pack", "1"}, {"same version", "example.pack", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			public, private := trustKey(t)
			path, digest := writeCompareFixture(t, tc.id, tc.version, previewFixture)
			signTrustFixture(t, path, "previous", private)
			modified := slices.Clone(args)
			modified[3], modified[4] = "--previous-manifest="+path, "--expected-previous-digest="+digest
			modified = append(modified, "--previous-trusted-key=previous="+hex.EncodeToString(public))
			assertCoverageDenied(t, modified...)
		})
	}
	modified := slices.Clone(args)
	modified[3], modified[4] = "--previous-manifest="+current.path, "--expected-previous-digest="+current.digest
	assertCoverageDenied(t, modified...)
}

func TestEvaluatePackSignedSampleFindingLimit(t *testing.T) {
	rules := `{"detectors":[{"rule_id":"rule","rule_version":"1","category":"secret","pattern":"x"}]}`
	_, _, args := signedSamplePair(t, rules, rules)
	for _, count := range []int{9999, 10000, 10001} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			out, stderr, err := executePackPreview(strings.Repeat("x", count), args...)
			if err != nil || stderr != "" {
				t.Fatalf("comparison: err=%v stderr=%q", err, stderr)
			}
			var got struct {
				Current, Previous sampleLimitSide
				Changed           bool `json:"matches_changed"`
				AtLimit           bool `json:"comparison_at_limit"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			if got.Changed || got.AtLimit != (count >= 10000) {
				t.Fatalf("unexpected comparison limit for %d findings", count)
			}
			for _, side := range []sampleLimitSide{got.Current, got.Previous} {
				assertSampleLimit(t, side, count)
			}
		})
	}
}

type sampleLimitSide struct {
	AtLimit bool              `json:"at_finding_limit"`
	Matches []json.RawMessage `json:"matches"`
}

func assertSampleLimit(t *testing.T, side sampleLimitSide, count int) {
	t.Helper()
	if side.AtLimit != (count >= 10000) || len(side.Matches) != min(count, 10000) {
		t.Fatalf("unexpected limit report for %d findings", count)
	}
}
