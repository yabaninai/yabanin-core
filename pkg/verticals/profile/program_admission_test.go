package profile_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func TestProgramAdmission(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{`"program":`, `"report":null,"program":`}, {`"program":`, `"transform":{},"program":`}, {`"version":1`, `"version":2`}, {`"version":1`, `"version":null`}, {`"version":1`, `"version":1,"mandatory":true`},
		{`"op":"require_member"`, `"op":"require_member","\u006fp":"require_member"`}, {`"op":"set_allow"`, `"op":"require_member"`}, {`"op":"region_allow"`, `"op":"region_allow","state":"pool"`},
		{`"pattern":"item"`, `"pattern":"["`}, {`"matcher":"serial"`, `"matcher":"missing"`}, {`"matcher":"serial"`, `"matcher":"tags"`}, {`"type":"tag"`, `"TYPE":"tag"`},
		{`"state":"pool"`, `"state":"items"`}, {`"state":"items"`, `"state":"pool"`}, {`"source":"prompt_system"`, `"source":"both"`}, {`"field":"model_requested"`, `"field":"cookie"`},
		{`"op":"put_on_match"`, `"op":"run"`}, {`"kind":"string_map"`, `"kind":"socket"`}, {`"message":"missing %q"`, `"message":"missing %q %s"`}, {`"message":"missing %q"`, `"message":"missing"`},
		{`"prefix_runes":1`, `"prefix_runes":3`}, {`"name":"slots"`, `"name":"shelf"`}, {`"count_from":"original"`, `"count_from":"rewritten"`}, {`"kind":"number","value":3`, `"kind":"number"`},
		{`"bytes":2,`, ``}, {`"data_residency":"GLOBAL"`, `"data_residency":"global"`}, {`"blacklisted_countries":[]`, `"blacklisted_countries":null`},
		{`"metadata_init":"on_success"`, `"metadata_init":"always"`}, {`"collect":"all_occurrences"`, `"collect":"first_rule"`}, {`"encoding":"json_v1"`, `"encoding":"other"`},
	} {
		t.Run(tc.to, func(t *testing.T) { rejectVariant(t, inventory, tc.from, tc.to) })
	}
}

func rejectVariant(t *testing.T, src, from, to string) {
	t.Helper()
	data := strings.Replace(src, from, to, 1)
	require.NotEqual(t, src, data)
	dir := t.TempDir()
	p, err := profile.Load(dir, "example.local", policy.RegionGlobal, writeProfile(t, dir, data))
	require.Nil(t, p)
	require.ErrorIs(t, err, profile.ErrInvalid)
}

func TestResourceAdmission(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{`"divisor":2`, `"divisor":0`}, {`"scale":10`, `"scale":0`}, {`"key":"small"`, `"key":"large"`}, {`"fraction":0.5`, `"fraction":1.1`},
		{`"kind":"model"`, `"kind":"model","decimals":1`}, {`"decimals":3`, `"decimals":-1`}, {`"aggregate":true`, `"org_keys":[]`}, {`"rate":4`, `"rate":null`},
	} {
		t.Run(tc.to, func(t *testing.T) { rejectVariant(t, resourceDoc(), tc.from, tc.to) })
	}
}

func TestMandatoryOverlap(t *testing.T) {
	rejectVariant(t, inventory, `"pattern":"item"`, `"pattern":"界1"`)
}

func TestSafeAdmissionDiagnostic(t *testing.T) {
	for _, tc := range []struct{ from, to, field string }{{`"pattern":"item"`, `"pattern":"[PRIVATE"`, "matchers.re2"}, {`"count_from":"original"`, `"count_from":"PRIVATE"`, "transform.steps.redact"}, {`"op":"redact"`, `"op":"PRIVATE"`, "transform.steps.op"}, {`"kind":"re2"`, `"kind":"PRIVATE"`, "program.matchers.kind"}, {`"op":"region_allow"`, `"op":"PRIVATE"`, "program.evaluate.checks[2].op"}, {`"message":"pool %q"`, `"message":"PRIVATE"`, "program.evaluate.checks[3].set_allow"}} {
		dir := t.TempDir()
		pin := writeProfile(t, dir, strings.Replace(inventory, tc.from, tc.to, 1))
		_, err := profile.Load(dir, "example.local", policy.RegionGlobal, pin)
		require.ErrorIs(t, err, profile.ErrInvalid)
		require.ErrorContains(t, err, tc.field)
		require.NotContains(t, err.Error(), "PRIVATE")
	}
}

func TestProgramLimits(t *testing.T) {
	for _, tc := range []struct {
		at, entry string
		n         int
	}{
		{`"terms":[`, `"term%d",`, 65}, {`"checks":[`, `{"op":"region_allow","message":"%d %%q"},`, 33},
		{`"matchers":{`, `"m%d":{"kind":"substring","source":"prompt","fold":"both","collect":"first_rule","terms":["a"],"type":"hit","message":"hit %%q","code":1},`, 17},
		{`"fields":[`, `{"name":"f%d","kind":"number","value":0},`, 33}, {`"steps":[`, `{"op":"annotate","literals":{"m%d":"v"}},`, 33},
	} {
		var entries strings.Builder
		for i := 0; i < tc.n; i++ {
			fmt.Fprintf(&entries, tc.entry, i)
		}
		rejectVariant(t, inventory, tc.at, tc.at+entries.String())
	}
}

func TestProgramAbsentCapabilities(t *testing.T) {
	p, err := loadExample(t, example).Program()
	require.Nil(t, p)
	require.ErrorIs(t, err, profile.ErrCapability)
	p, err = loadExample(t, inventory).Program()
	require.NoError(t, err)
	_, e1 := p.GetFactor("x")
	_, e2 := p.GetBudget("x")
	_, e3 := p.Estimate("x", 1)
	_, e4 := p.EstimateUnits("x")
	_, e5 := p.Findings("none", verticals.Request{})
	_, _, e6 := p.Redact("tags", "text")
	_, e7 := p.Size("x")
	_, e8 := p.Contains("items", "v")
	for _, e := range []error{e1, e2, e3, e4, e5, e6, e7, e8, p.SetBudget("x", profile.Budget{}), p.SetFactor(profile.Factor{}), p.Add("items", "x"), p.Remove("none", "v")} {
		require.ErrorIs(t, e, profile.ErrCapability)
	}
}

func TestRequiredCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name  string
		major int
	}{{"remote_lookup", 1}, {"unknown.operator", 1}, {"local_operators", 2}} {
		dir := t.TempDir()
		raw := strings.Replace(inventory, `"local_operators":{"min_major":1,"max_major":1}`, fmt.Sprintf(`"%s":{"min_major":%d,"max_major":%d}`, tc.name, tc.major, tc.major), 1)
		p, err := profile.Load(dir, "example.local", policy.RegionGlobal, writeProfile(t, dir, raw))
		require.Nil(t, p)
		require.ErrorIs(t, err, profile.ErrCapability)
		require.ErrorContains(t, err, tc.name)
	}
}
