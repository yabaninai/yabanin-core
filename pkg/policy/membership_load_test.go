package policy_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	membershipLoadID     = "ca-test-membership"
	membershipLoadRegion = policy.Region("CA")
	membershipLoadJSON   = `{
  "schema_version": "policy.membership.v1",
  "pack_id": "ca-test-membership",
  "pack_version": "2.7-test",
  "region": "CA",
  "defaults": {
    "allowed_jurisdictions": ["CA"],
    "allowed_model_families": ["test-local"],
    "data_residency": "CA",
    "cross_border_allowed": false
  },
  "checks": [
    {"kind": "jurisdiction", "reason": "Outside the test jurisdiction"},
    {"kind": "family", "reason": "Family not in the test list"}
  ]
}
`
)

func TestLoadMembership(t *testing.T) {
	root := openMembershipLoadRoot(t, t.TempDir())
	writeMembershipLoadFile(t, root, membershipLoadID, membershipLoadJSON)
	pack, err := policy.LoadMembership(root, membershipLoadID, membershipLoadRegion, membershipLoadDigest(membershipLoadJSON))
	if err != nil || pack == nil {
		t.Fatalf("LoadMembership returned pack %p, err %v; want a pack and no error", pack, err)
	}
	if pack.ID() != membershipLoadID || pack.Version() != "2.7-test" || pack.Region() != membershipLoadRegion {
		t.Fatalf("pack identity = (%q, %q, %q); want (%q, %q, %q)",
			pack.ID(), pack.Version(), pack.Region(), membershipLoadID, "2.7-test", membershipLoadRegion)
	}
	input := policy.EvalContext{ModelRegion: "CA", UpstreamFamily: "test-local"}
	want := policy.Decision{Allowed: true, PackID: membershipLoadID, Region: membershipLoadRegion}
	if got := pack.Evaluate(t.Context(), input, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("allowed decision = %+v; want %+v", got, want)
	}
	input.UpstreamFamily = "test-remote"
	want = policy.Decision{
		PackID: membershipLoadID, Region: membershipLoadRegion,
		Reason: "Family not in the test list", Violations: []string{"family:test-remote"},
	}
	if got := pack.Evaluate(t.Context(), input, nil); !reflect.DeepEqual(got, want) {
		t.Errorf("denied decision = %+v; want %+v", got, want)
	}
	assertMembershipLoadRootOpen(t, root)
}

func TestLoadMembershipRejectsInvalidInput(t *testing.T) {
	digest := membershipLoadDigest(membershipLoadJSON)
	invalidJSON := membershipLoadJSON + "{"
	tests := []struct {
		name     string
		id       string
		region   policy.Region
		contents string
		digest   string
	}{
		{"mismatched ID", "other-membership", membershipLoadRegion, membershipLoadJSON, digest},
		{"mismatched region", membershipLoadID, "NZ", membershipLoadJSON, digest},
		{"missing file", membershipLoadID, membershipLoadRegion, "", digest},
		{"stale digest", membershipLoadID, membershipLoadRegion, membershipLoadJSON + "\n", digest},
		{"uppercase digest", membershipLoadID, membershipLoadRegion, membershipLoadJSON, strings.ToUpper(digest)},
		{"invalid JSON with matching digest", membershipLoadID, membershipLoadRegion, invalidJSON, membershipLoadDigest(invalidJSON)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := openMembershipLoadRoot(t, t.TempDir())
			if tt.contents != "" {
				writeMembershipLoadFile(t, root, tt.id, tt.contents)
			}
			assertMembershipLoadRejected(t, root, tt.id, tt.region, tt.digest)
		})
	}
}

func TestLoadMembershipRejectsTraversal(t *testing.T) {
	parent := openMembershipLoadRoot(t, t.TempDir())
	writeMembershipLoadFile(t, parent, membershipLoadID, membershipLoadJSON)
	if err := parent.Mkdir("nested", 0o700); err != nil {
		t.Fatal(err)
	}
	root := openMembershipLoadRoot(t, filepath.Join(parent.Name(), "nested"))
	digest := membershipLoadDigest(membershipLoadJSON)
	assertMembershipLoadRejected(t, root, "../"+membershipLoadID, membershipLoadRegion, digest)
	assertMembershipLoadRejected(t, parent, "nested/../"+membershipLoadID, membershipLoadRegion, digest)
}

func assertMembershipLoadRejected(t *testing.T, root *os.Root, id string, region policy.Region, digest string) {
	t.Helper()
	pack, err := policy.LoadMembership(root, id, region, digest)
	if err == nil || pack != nil {
		t.Errorf("LoadMembership(%q, %q) returned pack %p, err %v; want nil pack and an error", id, region, pack, err)
	}
	assertMembershipLoadRootOpen(t, root)
}

func assertMembershipLoadRootOpen(t *testing.T, root *os.Root) {
	t.Helper()
	if _, err := root.Stat("."); err != nil {
		t.Errorf("caller cannot use root after LoadMembership: %v", err)
	}
}

func openMembershipLoadRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Errorf("close caller's root: %v", err)
		}
	})
	return root
}

func writeMembershipLoadFile(t *testing.T, root *os.Root, id, contents string) {
	t.Helper()
	if err := root.WriteFile(id+".json", []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func membershipLoadDigest(contents string) string {
	sum := sha256.Sum256([]byte(contents))
	return hex.EncodeToString(sum[:])
}
