package guardhooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func jsonStagePack(t *testing.T, version string, content []byte) (string, []byte) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "detector.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	manifest := PackManifest{SchemaVersion: GuardPackManifestVersion, PackID: "user.json", PackVersion: version, RuntimeAPI: RuntimeVersion,
		Files: []PackFile{{Path: "detector.json", SHA256: hex.EncodeToString(sum[:])}}}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPack(root, manifest); err != nil {
		t.Fatalf("fixture digest verification: %v", err)
	}
	return root, data
}

func jsonStageActive(t *testing.T) (*PackLifecycle, *synchronizedLifecycleCAS) {
	t.Helper()
	root, manifest := jsonStagePack(t, "1", []byte(`{"detectors":[{"rule_id":"first","rule_version":"1","category":"secret","pattern":"JSON_FIRST_[0-9]+","extension":{"enabled":true}},{"rule_id":"second","rule_version":"1","category":"secret","pattern":"JSON_SECOND_[0-9]+"}]}`))
	cas := &synchronizedLifecycleCAS{version: BuiltinChainVersion}
	lifecycle := NewPackLifecycle(BuiltinChainVersion, ModeDeny, cas)
	if _, err := lifecycle.Stage(root, manifest); err != nil {
		t.Fatalf("stage v1: %v", err)
	}
	if err := lifecycle.Activate(context.Background()); err != nil {
		t.Fatalf("activate v1: %v", err)
	}
	return lifecycle, cas
}

func assertJSONStageActive(t *testing.T, lifecycle *PackLifecycle, cas *synchronizedLifecycleCAS) {
	t.Helper()
	if lifecycle.current != "user.json@1" || cas.version != "user.json@1" {
		t.Fatalf("active version = %q, durable version = %q", lifecycle.current, cas.version)
	}
	for _, input := range []string{"JSON_FIRST_7", "JSON_SECOND_8"} {
		if _, hits, err := lifecycle.ActiveHook().Apply(input); !errors.Is(err, ErrDenied) || len(hits) == 0 {
			t.Errorf("active denial for %q: hits=%#v err=%v", input, hits, err)
		}
	}
	if _, _, err := lifecycle.ActiveHook().Apply("ordinary input"); err != nil {
		t.Errorf("ordinary input denied: %v", err)
	}
}

func TestDetectorJSONStageRejectsAmbiguity(t *testing.T) {
	cases := []struct {
		name    string
		content []byte
	}{
		{"case-folded field", []byte(`{"detectors":[{"rule_id":"r","rule_version":"1","category":"secret","pattern":"SAFE","PATTERN":"EVIL"}]}`)},
		{"repeated rule_id", []byte(`{"detectors":[{"rule_id":"r","rule_id":"other","rule_version":"1","category":"secret","pattern":"EVIL"}]}`)},
		{"invalid UTF-8", []byte("{\"detectors\":[{\"rule_id\":\"r\",\"rule_version\":\"1\",\"category\":\"secret\",\"pattern\":\"EVIL_\xff\"}]}")},
		{"unpaired surrogate", []byte(`{"detectors":[{"rule_id":"r","rule_version":"1","category":"secret","pattern":"EVIL_\ud800"}]}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lifecycle, cas := jsonStageActive(t)
			assertJSONStageActive(t, lifecycle, cas)
			root, manifest := jsonStagePack(t, "2", tc.content)
			if _, err := lifecycle.Stage(root, manifest); err == nil {
				t.Error("ambiguous detector.json was staged")
			}
			assertJSONStageActive(t, lifecycle, cas)
		})
	}
}

func TestRejectedPackKeepsEarlierStage(t *testing.T) {
	lifecycle, cas := jsonStageActive(t)
	next, nextManifest := jsonStagePack(t, "2", []byte(`{"detectors":[{"rule_id":"next","rule_version":"2","category":"secret","pattern":"JSON_NEXT_[0-9]+"}]}`))
	if _, err := lifecycle.Stage(next, nextManifest); err != nil {
		t.Fatal(err)
	}
	root, manifest := jsonStagePack(t, "3", []byte(`{"detectors":[{"rule_id":"bad","rule_version":"3","category":"secret","pattern":"JSON_BAD","pattern":"OTHER"}]}`))
	if _, err := lifecycle.Stage(root, manifest); err == nil {
		t.Fatal("conflicting patterns replaced staged pack")
	}
	assertJSONStageActive(t, lifecycle, cas)
	if lifecycle.StagedVersion() != "user.json@2" {
		t.Fatal("lost staged revision")
	}
	if err := lifecycle.Activate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := lifecycle.ActiveHook().Apply("JSON_NEXT_42"); !errors.Is(err, ErrDenied) {
		t.Fatal("lost staged rule")
	}
	if _, _, err := lifecycle.ActiveHook().Apply("JSON_BAD OTHER"); err != nil {
		t.Fatal("refused stage leaked into active policy")
	}
}

func TestDetectorExtensionJSON(t *testing.T) {
	const prefix = `{"detectors":[{"rule_id":"tag","rule_version":"1","category":"secret","pattern":"TAG_[0-9]+"}],"extra":`
	nested := func(depth int) string { return strings.Repeat("[", depth) + "0" + strings.Repeat("]", depth) }
	for _, tc := range []struct {
		name, value string
		ok          bool
	}{
		{"valid", `{"nested":{"k":"a"},"other":{"k":"b"}}`, true},
		{"duplicate", `{"k":"first","\u006b":"second"}`, false},
		{"malformed UTF-8", "\"\xff\"", false},
		{"unpaired surrogate", `"\ud800"`, false},
		{"at JSON depth limit", nested(9999), true},
		{"past JSON depth limit", nested(10000), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, manifest := jsonStagePack(t, "1", []byte(prefix+tc.value+"}"))
			_, rules, err := LoadDetectorPack(root, manifest)
			if (err == nil) != tc.ok || (len(rules) > 0) != tc.ok {
				t.Fatalf("unexpected extension acceptance: rules=%d err=%v", len(rules), err)
			}
		})
	}
}
