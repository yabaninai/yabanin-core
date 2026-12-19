package profile_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals/education"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
	"github.com/reireirei/yabanin/pkg/verticals/legal"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func TestLegacyAdaptersRefuseProgramMembers(t *testing.T) {
	for _, body := range []string{inventory, strings.Replace(inventory, `"version":1`, `"version":-1`, 1)} {
		for _, id := range []string{education.ID, legal.ID} {
			dir := t.TempDir()
			doc := strings.Replace(body, "example.local", id, 1)
			if id == education.ID {
				doc = strings.Replace(doc, `"region":"GLOBAL"`, `"region":"US"`, 1)
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, id+".json"), []byte(doc), 0600))
			pin := fmt.Sprintf("%x", sha256.Sum256([]byte(doc)))
			var err error
			if id == education.ID {
				_, err = education.Load(dir, pin)
			} else {
				_, err = legal.Load(dir, pin)
			}
			require.ErrorContains(t, err, "unsupported program")
		}
	}
}

func TestPinnedProgramBinding(t *testing.T) {
	dir := t.TempDir()
	pin := writeProfile(t, dir, inventory)
	asset := installed.Asset{ID: "example.local", Region: "GLOBAL", Digest: pin}
	var serving installed.Snapshot
	require.ErrorContains(t, serving.Bind(asset, dir, pin).Err(), "unsupported program")
	asset.AllowProgram = true
	var first, second, broken installed.Snapshot
	rev := first.Bind(asset, dir, pin)
	p, err := rev.Program()
	require.NoError(t, err)
	require.NoError(t, p.Add("pool", "a"))
	rev.SetRules(policy.ResidencyRule{})
	in := policy.EvalContext{ModelRequested: "b"}
	require.Equal(t, []string{`pool "b"`}, rev.Evaluate(t.Context(), in, nil).Violations)
	in.ModelRequested = "a"
	require.True(t, rev.Evaluate(t.Context(), in, nil).Allowed)
	q, err := second.Bind(asset, dir, pin).Program()
	require.NoError(t, err)
	size, err := q.Size("pool")
	require.NoError(t, err)
	require.Zero(t, size)
	bad := broken.Bind(asset, dir, strings.Repeat("0", 64))
	_, err = bad.Program()
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	_, err = broken.Bind(asset, dir, pin).Program()
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.Empty(t, bad.Digest())
	newPin := writeProfile(t, dir, example)
	same, err := first.Bind(asset, dir, newPin).Program()
	require.NoError(t, err)
	require.Same(t, p, same)
	require.Equal(t, pin, rev.Digest())
	out, err := rev.Report(t.Context(), "org", "", "", "")
	require.ErrorIs(t, err, profile.ErrScope)
	require.Nil(t, out)
	var legacy installed.Snapshot
	_, err = legacy.Bind(asset, dir, newPin).Program()
	require.ErrorIs(t, err, profile.ErrCapability)
}

const rehearsal = `{"schema_version":"vertical.profile.v1","pack_id":"rehearsal.local","pack_version":"1","region":"GLOBAL","name":"Rehearsal","description":"Cast list","defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["demo"],"data_residency":"GLOBAL","cross_border_allowed":false},"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1}},"state":{"cast":{"kind":"string_set","empty":"allow"}},"evaluate":{"reason":"join","separator":";","checks":[{"op":"set_allow","state":"cast","field":"org_id","message":"absent %q"},{"op":"region_allow","message":"location %q"}]},"transform":{"metadata_init":"on_write","steps":[]},"report":{"encoding":"json_v1","fields":[{"name":"actors","kind":"cardinality","state":"cast"}]}}}`

func TestConcurrentRehearsal(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rehearsal.local.json"), []byte(rehearsal), 0600))
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte(rehearsal)))
	var s installed.Snapshot
	rev := s.Bind(installed.Asset{ID: "rehearsal.local", Region: "GLOBAL", AllowProgram: true}, dir, pin)
	r, err := rev.Program()
	require.NoError(t, err)
	require.NoError(t, r.Add("cast", "stage"))
	in := policy.EvalContext{OrgID: "guest"}
	require.Equal(t, `absent "guest"`, rev.Evaluate(t.Context(), in, &policy.ResidencyRule{}).Reason)
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			rev.SetRules(policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}})
			if err := r.Add("cast", "extra"); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Go(func() {
		for range 100 {
			allowed, err := r.Contains("cast", "stage")
			if err != nil || !allowed {
				t.Error("lost stage membership", err)
			}
			if rev.Evaluate(t.Context(), in, nil).Allowed {
				t.Error("allowed guest")
			}
			_ = rev.DefaultRules()
		}
	})
	wg.Wait()
}
