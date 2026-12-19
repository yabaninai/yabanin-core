package trcli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestEvaluatePackFilePath(t *testing.T) {
	path, digest := writePreviewFixture(t)
	t.Chdir(filepath.Dir(path))
	const name = "preview config (local).pack"
	if err := os.Rename(filepath.Base(path), name); err != nil {
		t.Fatal(err)
	}
	out, _, err := executePackPreview("TOKEN_42", "--manifest", name)
	if err != nil {
		t.Fatal(err)
	}
	var report packPreviewReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Digest != digest || len(report.Matches) != 1 || report.Matches[0].RuleID != "a-rule" {
		t.Fatalf("bare filename yielded %+v", report)
	}
	other, _ := writePreviewFixture(t)
	dir := filepath.Dir(other)
	if err := os.Rename(other, filepath.Join(dir, filepath.Base(dir))); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"/", "/.", "/missing/.."} {
		t.Run("suffix "+suffix, func(t *testing.T) {
			assertTrustDenied(t, "--manifest", dir+suffix)
			assertTrustDenied(t, "--manifest", name, "--previous-manifest", dir+suffix)
		})
	}
}
