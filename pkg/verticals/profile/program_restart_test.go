package profile

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

func TestRestartBudget(t *testing.T) {
	r := expression{ID: "r", Pattern: "a+b|a"}
	require.True(t, r.compile())
	m := detector{rules: []expression{r}}
	f, err := m.find(verticals.Request{Prompt: "aaaaaaaa"}, &workBudget{matches: 16, bytes: 20})
	require.ErrorIs(t, err, ErrLimit)
	require.Nil(t, f)
}

func TestCompiledExpressionLimit(t *testing.T) {
	r := expression{ID: "r", Pattern: "(?:abcde){1000}"}
	require.False(t, r.compile())
}

func TestRestartPreservesContext(t *testing.T) {
	for _, pattern := range []string{`^a|b`, `(?m)^a|$`, `\ba|\B界`, `a*`, `\Qabc`} {
		r := expression{ID: "r", Pattern: pattern}
		require.True(t, r.compile())
		text := "aa界b\na界 abc"
		got, err := (&workBudget{matches: 100, bytes: 10000}).spans(r, text)
		require.NoError(t, err)
		require.Equal(t, r.re.FindAllStringIndex(text, -1), got, pattern)
	}
}

func TestStaleProgramCommit(t *testing.T) {
	p := &Program{sets: map[string]map[string]bool{"pool": {}}, tables: map[string]map[string]string{"items": {}}}
	p.pipeline.actions = []action{func(tx *execution) error {
		tx.annotate("staged", "yes")
		tx.puts = append(tx.puts, pendingPut{"items", "key", "value"})
		return p.Add("pool", "new")
	}}
	meta := map[string]string{"keep": "yes"}
	out, err := p.transform(verticals.Request{Metadata: meta})
	require.ErrorIs(t, err, ErrConcurrent)
	require.Equal(t, verticals.Response{Deny: true}, out)
	require.Equal(t, map[string]string{"keep": "yes"}, meta)
	require.Empty(t, p.tables["items"])
}

func TestEmptyEffectPipeline(t *testing.T) {
	for _, effect := range []string{"mandatory", "advisory"} {
		x := pipeline{Effect: effect}
		require.ErrorIs(t, x.validateEffect(), ErrInvalid)
	}
	p := Program{pipeline: pipeline{Effect: "advisory"}}
	out, err := p.transform(verticals.Request{Prompt: "original"})
	require.NoError(t, err)
	require.Equal(t, "advisory", out.Metadata["redaction_effect"])
	require.Equal(t, "original", out.Prompt)
}
