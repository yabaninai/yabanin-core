package verticals_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// TestRegistry registers and retrieves verticals.
func TestRegistry(t *testing.T) {
	reg := verticals.NewRegistry()

	// Register a test vertical.
	testV := &testVertical{id: "test_v1"}
	if err := reg.Register(testV); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Retrieve and verify.
	got := reg.Get("test_v1")
	if got == nil {
		t.Fatal("expected test_v1, got nil")
	}
	if got.ID() != "test_v1" {
		t.Errorf("expected test_v1, got %s", got.ID())
	}

	// Duplicate register should fail.
	if err := reg.Register(testV); err == nil {
		t.Error("expected duplicate register to fail")
	}

	// List should include our vertical.
	list := reg.List()
	found := false
	for _, id := range list {
		if id == "test_v1" {
			found = true
			break
		}
	}
	if !found {
		t.Error("list did not contain test_v1")
	}

	// Unregister.
	if err := reg.Unregister("test_v1"); err != nil {
		t.Fatalf("unregister: %v", err)
	}
	if reg.Get("test_v1") != nil {
		t.Error("expected nil after unregister")
	}
}

// TestRegistryEnableFor tests org-level enable/disable.
func TestRegistryEnableFor(t *testing.T) {
	reg := verticals.NewRegistry()

	testV := &testVertical{id: "v1"}
	if err := reg.Register(testV); err != nil {
		t.Fatalf("register: %v", err)
	}

	// Enable for org.
	if err := reg.EnableFor("org-1", "v1"); err != nil {
		t.Fatalf("enable: %v", err)
	}

	enabled := reg.EnabledFor("org-1")
	if len(enabled) != 1 || enabled[0] != "v1" {
		t.Errorf("expected [v1], got %v", enabled)
	}

	// Double enable should be no-op.
	if err := reg.EnableFor("org-1", "v1"); err != nil {
		t.Error("expected double enable to succeed")
	}

	// Disable.
	if err := reg.DisableFor("org-1", "v1"); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if len(reg.EnabledFor("org-1")) != 0 {
		t.Error("expected empty after disable")
	}

	// Disable non-existent should fail.
	if err := reg.DisableFor("org-1", "v1"); err == nil {
		t.Error("expected error disabling non-enabled vertical")
	}
}

// TestRegistryPreTransform runs Transform on all enabled verticals.
func TestRegistryPreTransform(t *testing.T) {
	reg := verticals.NewRegistry()

	testV := &testVertical{id: "v1"}
	if err := reg.Register(testV); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := reg.EnableFor("org-1", "v1"); err != nil {
		t.Fatalf("enable: %v", err)
	}

	ctx := context.Background()
	in := verticals.Request{
		OrgID:          "org-1",
		ModelRequested: "gpt-4o",
		Prompt:         "hello",
		Metadata:       make(map[string]string),
	}

	newCtx, newIn, err := reg.PreTransform(ctx, "org-1", in)
	if err != nil {
		t.Fatalf("pre-transform: %v", err)
	}

	// Verify the test vertical's Transform was called.
	if newIn.Metadata["v1_transformed"] != "true" {
		t.Error("expected v1_transformed=true")
	}
	_ = newCtx
}

// testVertical is a minimal Vertical implementation for testing.
type testVertical struct {
	id string
}

func (v *testVertical) ID() string            { return v.id }
func (v *testVertical) Region() policy.Region { return "GLOBAL" }
func (v *testVertical) Name() string          { return "Test Vertical" }
func (v *testVertical) Description() string   { return "Test vertical for unit tests" }
func (v *testVertical) DefaultRules() policy.ResidencyRule {
	return policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"GLOBAL"},
		AllowedModelFamilies: []string{"*"},
		DataResidency:        "GLOBAL",
	}
}
func (v *testVertical) Evaluate(_ context.Context, in policy.EvalContext, overrideRules *policy.ResidencyRule) policy.Decision {
	return policy.Decision{Allowed: true, Region: "GLOBAL", PackID: v.id}
}
func (v *testVertical) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	in.Metadata["v1_transformed"] = "true"
	return ctx, verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt}, nil
}
func (v *testVertical) Report(_ context.Context, orgID, from, until, mode string) ([]byte, error) {
	return []byte(`{"vertical":"test","org_id":"` + orgID + `"}`), nil
}

type sparseVertical struct{ *testVertical }

func (v *sparseVertical) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	return ctx, verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: map[string]string{"seen": in.Metadata["v1_transformed"]},
	}, nil
}

func TestRegistryMetadataChain(t *testing.T) {
	reg := verticals.NewRegistry()
	for _, v := range []verticals.Vertical{&testVertical{id: "first"}, &sparseVertical{&testVertical{id: "next"}}} {
		require.NoError(t, reg.Register(v))
		require.NoError(t, reg.EnableFor("selected", v.ID()))
	}

	in := verticals.Request{Metadata: map[string]string{"source": "caller"}}
	_, out, err := reg.PreTransform(t.Context(), "selected", in)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"source": "caller", "v1_transformed": "true", "seen": "true"}, out.Metadata)
	require.Equal(t, map[string]string{"source": "caller"}, in.Metadata)
	_, untouched, err := reg.PreTransform(t.Context(), "neighbor", in)
	require.NoError(t, err)
	require.Equal(t, in, untouched)
}

type replacementVertical struct {
	*testVertical
	fields map[string]string
}

func (*replacementVertical) ReplacesMetadata() bool { return true }

func (v *replacementVertical) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	return ctx, verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt, Metadata: v.fields}, nil
}

func TestRegistryOwnsReplacementMetadata(t *testing.T) {
	reg := verticals.NewRegistry()
	source := &replacementVertical{&testVertical{id: "replace"}, map[string]string{"v1_transformed": "owned"}}
	for _, v := range []verticals.Vertical{source, &sparseVertical{&testVertical{id: "merge"}}} {
		require.NoError(t, reg.Register(v))
		require.NoError(t, reg.EnableFor("selected", v.ID()))
	}
	in := verticals.Request{Metadata: map[string]string{"obsolete": "old"}}
	_, out, err := reg.PreTransform(t.Context(), "selected", in)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"seen": "owned", "v1_transformed": "owned"}, out.Metadata)
	out.Metadata["v1_transformed"] = "consumer"
	require.Equal(t, map[string]string{"v1_transformed": "owned"}, source.fields)
	require.Equal(t, map[string]string{"obsolete": "old"}, in.Metadata)
}

type markedProgram struct {
	*profile.Pack
	eligible bool
}

func (p *markedProgram) TrafficEligible() bool { return p.eligible }

func TestRegistryProgramWithoutTrafficMarker(t *testing.T) {
	p := registryProgram(t)
	reg := verticals.NewRegistry()
	require.NoError(t, reg.Register(p))
	require.NoError(t, reg.EnableFor("org", p.ID()))
	in := verticals.Request{OrgID: "org", Prompt: "sample"}
	_, out, err := reg.PreTransform(t.Context(), "org", in)
	require.NoError(t, err)
	want := map[string]string{"checked": "yes"}
	require.Equal(t, want, out.Metadata)
	_, resp, err := verticals.EvaluateRequest(t.Context(), p, in, nil)
	require.NoError(t, err)
	require.False(t, resp.Deny)
	require.Equal(t, want, resp.Metadata)
}

func TestRegistryProgramWithTrafficMarker(t *testing.T) {
	p := &markedProgram{Pack: registryProgram(t), eligible: true}
	reg := verticals.NewRegistry()
	require.NoError(t, reg.Register(p))
	require.NoError(t, reg.EnableFor("existing", p.ID()))
	p.eligible = false
	require.ErrorIs(t, reg.EnableFor("new", p.ID()), verticals.ErrTrafficIneligible)
	require.Empty(t, reg.EnabledFor("new"))
	in := verticals.Request{OrgID: "existing", Prompt: "sample"}
	_, out, err := reg.PreTransform(t.Context(), "existing", in)
	require.NoError(t, err)
	require.Equal(t, in, out)
	_, resp, err := verticals.EvaluateRequest(t.Context(), p, in, nil)
	require.ErrorIs(t, err, verticals.ErrTrafficIneligible)
	require.True(t, resp.Deny)
	require.Empty(t, resp.Metadata)
}

func registryProgram(t *testing.T) *profile.Pack {
	t.Helper()
	const id = "registry_test"
	body := []byte(`{
		"schema_version":"vertical.profile.v1", "pack_id":"registry_test", "pack_version":"1",
		"region":"GLOBAL", "name":"Registry test", "description":"Request annotation",
		"defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["demo"],"data_residency":"GLOBAL","cross_border_allowed":false},
		"program":{
			"version":1, "requires":{"local_operators":{"min_major":1,"max_major":1}},
			"evaluate":{"reason":"empty","checks":[]},
			"transform":{"metadata_init":"on_write","steps":[{"op":"annotate","literals":{"checked":"yes"}}]},
			"report":{"encoding":"json_v1","fields":[{"name":"sample","kind":"number","value":1}]}
		}
	}`)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, id+".json"), body, 0o600))
	p, err := profile.Load(dir, id, "GLOBAL", fmt.Sprintf("%x", sha256.Sum256(body)))
	require.NoError(t, err)
	return p
}
