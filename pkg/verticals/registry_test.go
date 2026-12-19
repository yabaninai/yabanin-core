package verticals

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
)

// TestRegistry registers and retrieves verticals.
func TestRegistry(t *testing.T) {
	reg := NewRegistry()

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
	reg := NewRegistry()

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
	reg := NewRegistry()

	testV := &testVertical{id: "v1"}
	if err := reg.Register(testV); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := reg.EnableFor("org-1", "v1"); err != nil {
		t.Fatalf("enable: %v", err)
	}

	ctx := context.Background()
	in := Request{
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
func (v *testVertical) Transform(ctx context.Context, in Request) (context.Context, Response, error) {
	in.Metadata["v1_transformed"] = "true"
	return ctx, Response{Model: in.ModelRequested, Prompt: in.Prompt}, nil
}
func (v *testVertical) Report(_ context.Context, orgID, from, until, mode string) ([]byte, error) {
	return []byte(`{"vertical":"test","org_id":"` + orgID + `"}`), nil
}

type sparseVertical struct{ *testVertical }

func (v *sparseVertical) Transform(ctx context.Context, in Request) (context.Context, Response, error) {
	return ctx, Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: map[string]string{"seen": in.Metadata["v1_transformed"]},
	}, nil
}

func TestRegistryMetadataChain(t *testing.T) {
	reg := NewRegistry()
	for _, v := range []Vertical{&testVertical{id: "first"}, &sparseVertical{&testVertical{id: "next"}}} {
		require.NoError(t, reg.Register(v))
		require.NoError(t, reg.EnableFor("selected", v.ID()))
	}

	in := Request{Metadata: map[string]string{"source": "caller"}}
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

func (v *replacementVertical) Transform(ctx context.Context, in Request) (context.Context, Response, error) {
	return ctx, Response{Model: in.ModelRequested, Prompt: in.Prompt, Metadata: v.fields}, nil
}

func TestRegistryOwnsReplacementMetadata(t *testing.T) {
	reg := NewRegistry()
	source := &replacementVertical{&testVertical{id: "replace"}, map[string]string{"v1_transformed": "owned"}}
	for _, v := range []Vertical{source, &sparseVertical{&testVertical{id: "merge"}}} {
		require.NoError(t, reg.Register(v))
		require.NoError(t, reg.EnableFor("selected", v.ID()))
	}
	in := Request{Metadata: map[string]string{"obsolete": "old"}}
	_, out, err := reg.PreTransform(t.Context(), "selected", in)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"seen": "owned", "v1_transformed": "owned"}, out.Metadata)
	out.Metadata["v1_transformed"] = "consumer"
	require.Equal(t, map[string]string{"v1_transformed": "owned"}, source.fields)
	require.Equal(t, map[string]string{"obsolete": "old"}, in.Metadata)
}
