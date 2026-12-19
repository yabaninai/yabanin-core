package profile_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const inventory = `{"schema_version":"vertical.profile.v1","pack_id":"example.local","pack_version":"1","region":"GLOBAL","name":"Inventory","description":"Local inventory",
"defaults":{"allowed_jurisdictions":["GLOBAL"],"allowed_model_families":["local"],"cross_border_allowed":false,"data_residency":"GLOBAL","blacklisted_countries":[]},
"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1}},"state":{"pool":{"kind":"string_set","empty":"allow"},"items":{"kind":"string_map"}},
"matchers":{"tags":{"kind":"substring","source":"prompt_system","fold":"input_only","collect":"all_rules","terms":["blue","UPPER","red"],"type":"tag","message":"tag %q","code":17},
"serial":{"kind":"re2","source":"prompt","collect":"all_occurrences","hint":{"prefix_runes":1,"mask_all_through":2,"suffix":"~"},"rules":[{"id":"serial","pattern":"界[0-9]+","replacement":"item"},{"id":"item","pattern":"item","replacement":"box"}]}},
"evaluate":{"reason":"join","separator":" | ","checks":[{"op":"family_allow","message":"family %q"},{"op":"region_block_each","message":"blocked %q"},{"op":"region_allow","message":"region %q"},{"op":"set_allow","state":"pool","field":"model_requested","message":"pool %q"}]},
"transform":{"effect":"mandatory","metadata_init":"on_success","steps":[{"op":"require_member","state":"pool","field":"model_requested","message":"missing %q"},{"op":"put_on_match","matcher":"tags","state":"items","field":"model_requested","prefix":"bin-","bytes":2,"value":"seen"},{"op":"annotate","matcher":"tags","literals":{"flag":"yes"},"count_key":"tags"},{"op":"redact","matcher":"serial","count_from":"original","count_key":"serials","types_key":"kinds"}]},
"report":{"encoding":"json_v1","fields":[{"name":"shelf","kind":"string","value":"tools"},{"name":"owner","kind":"arg","arg":"org_id"},{"name":"entries","kind":"cardinality","state":"items","aggregate":true},{"name":"slots","kind":"number","value":3}]}}}`

func TestInventoryPolicy(t *testing.T) {
	p := loadExample(t, inventory)
	require.Equal(t, []policy.Region{}, p.DefaultRules().BlacklistedCountries)
	require.Nil(t, loadExample(t, strings.Replace(inventory, `,"blacklisted_countries":[]`, "", 1)).DefaultRules().BlacklistedCountries)
	r, err := p.Program()
	require.NoError(t, err)
	require.NoError(t, r.Add("pool", "tool"))
	require.NoError(t, r.Add("pool", "tool"))
	require.NoError(t, r.Remove("pool", "missing"))
	for _, tc := range []struct {
		key  string
		want bool
	}{{"tool", true}, {"Tool", false}} {
		got, err := r.Contains("pool", tc.key)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	n, err := r.Size("pool")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	in := policy.EvalContext{ModelRegion: "aa", UpstreamFamily: "LOCAL", ModelRequested: "other"}
	override := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"AA"}, AllowedModelFamilies: []string{"local"}, BlacklistedCountries: []policy.Region{"aa", "AA", "aa"}}
	for _, tc := range []struct {
		rules *policy.ResidencyRule
		want  []string
	}{
		{nil, []string{`family "LOCAL"`, `region "aa"`, `pool "other"`}},
		{&override, []string{`family "LOCAL"`, `blocked "aa"`, `blocked "aa"`, `region "aa"`, `pool "other"`}},
		{&policy.ResidencyRule{}, []string{`pool "other"`}},
	} {
		require.Equal(t, policy.Decision{PackID: "example.local", Region: "GLOBAL", Reason: strings.Join(tc.want, " | "), Violations: tc.want}, p.Evaluate(t.Context(), in, tc.rules))
	}
	require.NoError(t, r.Remove("pool", "tool"))
	allowed, err := r.Contains("pool", "other")
	require.NoError(t, err)
	require.True(t, allowed)
	require.Equal(t, policy.Decision{PackID: "example.local", Region: "GLOBAL", Allowed: true}, p.Evaluate(t.Context(), in, &policy.ResidencyRule{}))
}

func TestProgramNumberAndMessageBytes(t *testing.T) {
	raw := strings.NewReplacer(`"value":3`, `"value":9007199254740993`, `"pool %q"`, `"pool at 50%%: %q"`).Replace(inventory)
	p := loadExample(t, raw)
	r, err := p.Program()
	require.NoError(t, err)
	require.NoError(t, r.Add("pool", "one"))
	d := p.Evaluate(t.Context(), policy.EvalContext{ModelRequested: "two"}, &policy.ResidencyRule{})
	require.Equal(t, `pool at 50%: "two"`, d.Reason)
	out, err := r.Report("a", "", "", profile.ReportOptions{AllowAggregate: true})
	require.NoError(t, err)
	requireReportBytes(t, `{"shelf":"tools","owner":"a","entries":0,"slots":9007199254740993}`, out)
}

func requireReportBytes(t *testing.T, want string, report []byte) {
	t.Helper()
	if got := string(report); got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}
}

func TestInventoryTransform(t *testing.T) {
	p := loadExample(t, inventory)
	r, err := p.Program()
	require.NoError(t, err)
	in := verticals.Request{Prompt: "RED 界2 界123 item", SystemPrompt: "BLUE UPPER", ModelRequested: "界tool"}
	terms, err := r.Findings("tags", in)
	require.NoError(t, err)
	require.Equal(t, []profile.Finding{{Type: "tag", Message: `tag "blue"`, Code: 17}, {Type: "tag", Message: `tag "red"`, Code: 17}}, terms)
	text, f, err := r.Redact("serial", in.Prompt)
	require.NoError(t, err)
	require.Equal(t, "RED box box box", text)
	require.Equal(t, []profile.Finding{{Type: "serial", Hint: "**"}, {Type: "serial", Hint: "界~"}, {Type: "item", Hint: "i~"}}, f)
	ctx := t.Context()
	got, out, err := p.Transform(ctx, in)
	require.NoError(t, err)
	require.Same(t, ctx, got)
	require.Equal(t, verticals.Response{Model: "界tool", Prompt: text, Metadata: map[string]string{"flag": "yes", "tags": "2", "serials": "3", "kinds": "serial,item"}}, out)
	in.ModelRequested = "畑tool"
	_, _, err = p.Transform(ctx, in)
	require.NoError(t, err)
	b, err := r.Report(`a"<`, "", "", profile.ReportOptions{AllowAggregate: true})
	require.NoError(t, err)
	requireReportBytes(t, `{"shelf":"tools","owner":"a\"\u003c","entries":1,"slots":3}`, b)
	require.NoError(t, r.Add("pool", "other"))
	in.Metadata = map[string]string{"old": "keep"}
	in.ModelRequested = "blocked"
	got, out, err = p.Transform(ctx, in)
	require.Same(t, ctx, got)
	require.EqualError(t, err, `missing "blocked"`)
	require.Equal(t, verticals.Response{Deny: true, DenyReason: `missing "blocked"`}, out)
	require.Equal(t, map[string]string{"old": "keep"}, in.Metadata)
	size, err := r.Size("items")
	require.NoError(t, err)
	require.Equal(t, 1, size)
}

func TestProgramMetadataOwnership(t *testing.T) {
	before, after, _ := strings.Cut(inventory, `"steps":[`)
	_, after, _ = strings.Cut(after, `]},`)
	empty := strings.Replace(before, `"effect":"mandatory",`, "", 1) + `"steps":[]},` + after
	for _, tc := range []struct {
		name, raw string
		init      bool
	}{{"empty", empty, false}, {"on success", inventory, true}, {"on write", strings.Replace(inventory, "on_success", "on_write", 1), false}} {
		t.Run(tc.name, func(t *testing.T) {
			p := loadExample(t, tc.raw)
			in := verticals.Request{Prompt: "clean", ModelRequested: "m"}
			_, out, err := p.Transform(t.Context(), in)
			require.NoError(t, err)
			require.Equal(t, tc.init, out.Metadata != nil)
			require.Equal(t, "m", out.Model)
			require.Equal(t, "clean", out.Prompt)
			in.Metadata = map[string]string{"original": "kept"}
			_, out, err = p.Transform(t.Context(), in)
			require.NoError(t, err)
			out.Metadata["alias"] = "shared"
			require.Equal(t, "shared", in.Metadata["alias"])
		})
	}
}

func TestProgramProjections(t *testing.T) {
	for _, tc := range []struct {
		source, fold, collect string
		want                  []profile.Finding
	}{
		{"prompt", "both", "first_rule", []profile.Finding{{Type: "tag", Message: `tag "UPPER"`, Code: 17}}}, {"prompt_system", "both", "first_rule", []profile.Finding{{Type: "tag", Message: `tag "blue"`, Code: 17}}}, {"prompt", "input_only", "first_rule", nil},
	} {
		raw := strings.NewReplacer("prompt_system", tc.source, "input_only", tc.fold, "all_rules", tc.collect).Replace(inventory)
		p, err := loadExample(t, raw).Program()
		require.NoError(t, err)
		f, err := p.Findings("tags", verticals.Request{Prompt: "upper", SystemPrompt: "Blue"})
		require.NoError(t, err)
		require.Equal(t, tc.want, f)
	}
	p := loadExample(t, strings.Replace(inventory, `"effect":"mandatory"`, `"effect":"advisory","response":{"model":"requested","prompt":"original"}`, 1))
	_, out, err := p.Transform(t.Context(), verticals.Request{Prompt: "界12"})
	require.NoError(t, err)
	require.Equal(t, "界12", out.Prompt)
	require.Equal(t, "1", out.Metadata["serials"])
	require.Equal(t, "advisory", out.Metadata["redaction_effect"])
}

func TestMandatoryResidual(t *testing.T) {
	p := loadExample(t, strings.Replace(inventory, `"replacement":"box"`, `"replacement":"item"`, 1))
	in := verticals.Request{Prompt: "red item", Metadata: map[string]string{"keep": "yes"}}
	_, out, err := p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrRedaction)
	require.Equal(t, verticals.Response{Deny: true}, out)
	require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	r, err := p.Program()
	require.NoError(t, err)
	size, err := r.Size("items")
	require.NoError(t, err)
	require.Zero(t, size)
	text, findings, err := r.Redact("serial", in.Prompt)
	require.ErrorIs(t, err, profile.ErrRedaction)
	require.Empty(t, text)
	require.Nil(t, findings)
}

func TestProgramRawExport(t *testing.T) {
	raw := strings.NewReplacer("json_v1", "legacy_raw_strings", `"reason":"join","separator":" | "`, `"reason":"empty"`).Replace(inventory)
	p := loadExample(t, raw)
	r, err := p.Program()
	require.NoError(t, err)
	b, err := r.Report("q\"\n<", "", "", profile.ReportOptions{AllowAggregate: true})
	require.NoError(t, err)
	requireReportBytes(t, "{\"shelf\":\"tools\",\"owner\":\"q\"\n<\",\"entries\":0,\"slots\":3}", b)
	d := p.Evaluate(t.Context(), policy.EvalContext{}, nil)
	require.False(t, d.Allowed)
	require.Empty(t, d.Reason)
	require.Len(t, d.Violations, 2)
}

func TestRequestDerivedReportScope(t *testing.T) {
	for _, declared := range []bool{false, true} {
		raw := inventory
		if !declared {
			raw = strings.Replace(raw, `,"aggregate":true`, "", 1)
		}
		pack := loadExample(t, raw)
		p, err := pack.Program()
		require.NoError(t, err)
		for _, prompt := range []string{"clean", "red"} {
			_, _, err := pack.Transform(t.Context(), verticals.Request{OrgID: "writer", Prompt: prompt, ModelRequested: "model"})
			require.NoError(t, err)
			out, err := pack.Report(t.Context(), "reader", "", "", "")
			require.ErrorIs(t, err, profile.ErrScope)
			require.Nil(t, out)
		}
		out, err := p.Report("reader", "", "", profile.ReportOptions{AllowAggregate: true})
		if declared {
			require.NoError(t, err)
			require.Contains(t, string(out), `"entries":1`)
		} else {
			require.ErrorIs(t, err, profile.ErrScope)
			require.Nil(t, out)
		}
	}
}

func TestPipelineRollback(t *testing.T) {
	guard := `{"op":"require_member","state":"pool","field":"model_requested","message":"missing %q"}`
	late := strings.Replace(inventory, guard+`,`, "", 1)
	late = strings.Replace(late, `"types_key":"kinds"}]`, `"types_key":"kinds"},`+guard+`]`, 1)
	expanded := strings.Replace(inventory, `"replacement":"item"`, `"replacement":"`+strings.Repeat("x", 256)+`"`, 1)
	for _, tc := range []struct{ name, doc, text string }{{"late guard", late, "red 界12"}, {"expansion", expanded, "red " + strings.Repeat("界12 ", 5000)}} {
		t.Run(tc.name, func(t *testing.T) {
			p := loadExample(t, tc.doc)
			r, err := p.Program()
			require.NoError(t, err)
			require.NoError(t, r.Add("pool", "allowed"))
			model := "blocked"
			if tc.name == "expansion" {
				model = "allowed"
			}
			in := verticals.Request{ModelRequested: model, Prompt: tc.text, Metadata: map[string]string{"keep": "yes"}}
			_, out, err := p.Transform(t.Context(), in)
			require.Error(t, err)
			want := verticals.Response{Deny: true}
			if tc.name == "late guard" {
				want.DenyReason = `missing "blocked"`
			}
			require.Equal(t, want, out)
			require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
			n, err := r.Size("items")
			require.NoError(t, err)
			require.Zero(t, n)
		})
	}
}
