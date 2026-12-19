package verticals_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/education"
	"github.com/reireirei/yabanin/pkg/verticals/legal"
)

type recoveryRule interface {
	education.ResidencyRule | legal.ResidencyRule
}

type recoveryPack[R recoveryRule] interface {
	*education.Pack | *legal.Pack
	verticals.Vertical
	Name() string
	SetRules(R)
}

func TestEducationProfileRecovery(t *testing.T) {
	testProfileRecovery[education.ResidencyRule](t, education.New, education.Load, new(education.Pack), education.PackName)
}

func TestLegalProfileRecovery(t *testing.T) {
	testProfileRecovery[legal.ResidencyRule](t, legal.New, legal.Load, new(legal.Pack), legal.PackName)
}

func testProfileRecovery[R recoveryRule, P recoveryPack[R]](t *testing.T, newPack func() P, load func(string, string) (P, error), lazy P, shippedName string) {
	t.Helper()
	t.Run("shipped", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "assets")
		t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
		failed, untouched := newPack(), newPack()
		assertProfileUnavailable(t, failed)
		failed.SetRules(R(policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}}))
		assertProfileUnavailable(t, failed)

		copyRecoveryAssets(t, dir)
		fresh := newPack()
		assertProfileAvailable(t, fresh)
		assertProfileAvailable(t, lazy)
		assertProfileUnavailable(t, failed)
		assertProfileUnavailable(t, untouched)
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		assertProfileAvailable(t, fresh)
		assertProfileAvailable(t, lazy)
		assertProfileUnavailable(t, newPack())
	})
	t.Run("explicit", func(t *testing.T) {
		t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
		dir := recoveryAssets(t)
		const pinnedName = "Operator-pinned profile"
		digest, shippedDigest := pinRecoveryAsset(t, dir, lazy.ID(), shippedName, pinnedName)
		pinned, err := load(dir, digest)
		if err != nil || pinned == nil {
			t.Fatalf("Load with a valid pin: pack=%v, error=%v", pinned != nil, err)
		}

		shipped := recoveryAssets(t)
		t.Setenv("YABANIN_VERTICAL_ASSETS", shipped)
		assertProfileAvailable(t, newPack())
		for _, pair := range [][2]string{{shipped, ""}, {"", shippedDigest}, {dir, shippedDigest}} {
			if got, err := load(pair[0], pair[1]); err == nil || got != nil {
				t.Fatalf("Load(%q, %q): pack=%v, error=%v; want nil pack and error", pair[0], pair[1], got != nil, err)
			}
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		assertProfileAvailable(t, pinned)
		if got := pinned.Name(); got != pinnedName {
			t.Fatalf("pinned Name() = %q, want %q", got, pinnedName)
		}
	})
	t.Run("rules", func(t *testing.T) {
		t.Setenv("YABANIN_VERTICAL_ASSETS", recoveryAssets(t))
		checkRecoveryRules[R](t, newPack())
	})
}

func recoveryAssets(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	copyRecoveryAssets(t, dir)
	return dir
}

func copyRecoveryAssets(t *testing.T, dir string) {
	t.Helper()
	if err := os.CopyFS(dir, os.DirFS("../../packs/verticals")); err != nil {
		t.Fatal(err)
	}
}

func pinRecoveryAsset(t *testing.T, dir, id, shippedName, pinnedName string) (string, string) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	name := id + ".json"
	original, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	pinned := bytes.Replace(original, []byte(shippedName), []byte(pinnedName), 1)
	if bytes.Equal(pinned, original) {
		t.Fatalf("expected original label for %q", id)
	}
	if err := root.WriteFile(name, pinned, 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(pinned)), fmt.Sprintf("%x", sha256.Sum256(original))
}

func assertProfileUnavailable(t *testing.T, p verticals.Vertical) {
	t.Helper()
	ctx := t.Context()
	if report, err := p.Report(ctx, "org", "2026-01-01", "2026-02-01", "saas"); err == nil || len(report) != 0 {
		t.Fatalf("unavailable Report = %q, %v; want no report and an error", report, err)
	}
	if _, got, err := p.Transform(ctx, verticals.Request{Prompt: "ordinary prompt"}); err == nil || !got.Deny {
		t.Fatalf("unavailable Transform = %#v, %v; want a hard denial", got, err)
	}
	for _, override := range []*policy.ResidencyRule{nil, {}} {
		want := policy.Decision{PackID: p.ID(), Region: p.Region(), Reason: "vertical pack unavailable"}
		assertDecision(t, p.Evaluate(ctx, policy.EvalContext{ModelRegion: "US"}, override), want)
	}
}

func assertProfileAvailable(t *testing.T, p verticals.Vertical) {
	t.Helper()
	ctx := t.Context()
	reports := map[string]string{
		education.ID: `{"vertical":"education","org_id":"org","from":"2026-01-01","until":"2026-02-01","compliance":"ferpa"}`,
		legal.ID:     `{"vertical":"legal","org_id":"org","from":"2026-01-01","until":"2026-02-01","compliance":"attorney_privilege"}`,
	}
	if report, err := p.Report(ctx, "org", "2026-01-01", "2026-02-01", "saas"); err != nil || string(report) != reports[p.ID()] {
		t.Fatalf("available Report = %q, %v; want %q", report, err, reports[p.ID()])
	}
	in := verticals.Request{ModelRequested: "caller-model", Prompt: "ordinary prompt"}
	want := verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt}
	if _, got, err := p.Transform(ctx, in); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("available Transform = %#v, %v; want %#v", got, err, want)
	}
	assertDecision(t, p.Evaluate(ctx, policy.EvalContext{ModelRegion: "US"}, nil), policy.Decision{PackID: p.ID(), Region: p.Region(), Allowed: true})
}

func checkRecoveryRules[R recoveryRule, P recoveryPack[R]](t *testing.T, p P) {
	t.Helper()
	ctx := t.Context()
	input := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CA"}, AllowedModelFamilies: []string{"ca-family"}, BlacklistedCountries: []policy.Region{"US"}}
	want := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CA"}, AllowedModelFamilies: []string{"ca-family"}, BlacklistedCountries: []policy.Region{"US"}}
	override := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"us-family"}, BlacklistedCountries: []policy.Region{"CA"}}
	p.SetRules(R(input))
	changeRecoverySlices(input)
	got := p.DefaultRules()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultRules after SetRules input mutation = %#v, want %#v", got, want)
	}
	changeRecoverySlices(got)
	if got := p.DefaultRules(); !reflect.DeepEqual(got, want) {
		t.Fatalf("DefaultRules after returned rule mutation = %#v, want %#v", got, want)
	}
	in := policy.EvalContext{ModelRegion: "US"}
	allow := policy.Decision{PackID: p.ID(), Region: p.Region(), Allowed: true}
	deny := policy.Decision{PackID: p.ID(), Region: p.Region(), Violations: []string{`model region "US" not in allowed jurisdictions`}}
	assertDecision(t, p.Evaluate(ctx, in, nil), deny)
	assertDecision(t, p.Evaluate(ctx, in, &override), allow)
	assertDecision(t, p.Evaluate(ctx, in, nil), deny)

	start := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		<-start
		for range 256 {
			p.SetRules(R(override))
			p.SetRules(R(want))
		}
	})
	defer writer.Wait()
	close(start)
	for range 256 {
		if got := p.DefaultRules(); !reflect.DeepEqual(got, want) && !reflect.DeepEqual(got, override) {
			t.Fatalf("concurrent DefaultRules returned neither complete rule: %#v", got)
		}
		if got := p.Evaluate(ctx, in, nil); !reflect.DeepEqual(got, allow) && !reflect.DeepEqual(got, deny) {
			t.Fatalf("concurrent Evaluate returned neither complete decision: %#v", got)
		}
	}
}

func changeRecoverySlices(r policy.ResidencyRule) {
	r.AllowedJurisdictions[0] = "US"
	r.AllowedModelFamilies[0] = "changed-family"
	r.BlacklistedCountries[0] = "CA"
}
