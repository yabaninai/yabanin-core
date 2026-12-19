package guardhooks

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestManifestHashSurvivesReplicaOrder(t *testing.T) {
	root := t.TempDir()
	a := PackSource{Root: root + "/alpha"}
	z := PackSource{Root: root + "/zeta"}
	a.Manifest = secondRollbackPack(t, a.Root, "alpha", "FIRST_PATTERN")
	z.Manifest = secondRollbackPack(t, z.Root, "zeta", "SECOND_PATTERN")
	live := NewPackLifecycle(BuiltinChainVersion, ModeDeny, &lifecycleCAS{})
	if _, err := live.StageSources([]PackSource{z, a}); err != nil {
		t.Fatal(err)
	}
	if got := live.StagedVersion(); got != "alpha@1,zeta@1" {
		t.Fatalf("durable label = %q", got)
	}
	if err := live.Activate(t.Context()); err != nil {
		t.Fatal(err)
	}
	replica, err := LoadPackHook(ModeDeny, []PackSource{a, z})
	if err != nil {
		t.Fatal(err)
	}
	first, second := sha256.Sum256(a.Manifest), sha256.Sum256(z.Manifest)
	prefix := []byte("guardpacks.v1/manifests\x00")
	want := sha256.Sum256(append(append(prefix, first[:]...), second[:]...))
	if replica.ManifestSHA256() != hex.EncodeToString(want[:]) || live.ActiveHook().ManifestSHA256() != replica.ManifestSHA256() {
		t.Fatal("manifest proof disagrees with durable pack ID order")
	}
	z.Manifest = append(z.Manifest, '\n')
	changed, err := LoadPackHook(ModeDeny, []PackSource{a, z})
	if err != nil || changed.ManifestSHA256() == replica.ManifestSHA256() {
		t.Fatalf("changed manifest must change the proof: %v", err)
	}
}

func TestGroupRejectsDuplicateManifestID(t *testing.T) {
	root := t.TempDir()
	a := PackSource{Root: root + "/one"}
	b := PackSource{Root: root + "/two"}
	body := []byte(`{"detectors":[{"rule_id":"shared","rule_version":"1","category":"secret","pattern":"SAMPLE"}]}`)
	a.Manifest = p8finPack(t, a.Root, body, "shared", "1")
	b.Manifest = p8finPack(t, b.Root, body, "shared", "2")
	live := NewPackLifecycle(BuiltinChainVersion, ModeDeny, &lifecycleCAS{})
	if _, err := live.StageSources([]PackSource{a, b}); err == nil || live.StagedVersion() != "" {
		t.Fatal("two sources cannot share one durable directory")
	}
	if _, err := LoadPackHook(ModeDeny, []PackSource{a, b}); err == nil {
		t.Fatal("duplicate ID loaded on a replica")
	}
}
