package profile_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

func TestProgramMatchingBudget(t *testing.T) {
	p := loadExample(t, inventory)
	r, err := p.Program()
	require.NoError(t, err)
	for _, text := range []string{strings.Repeat("item ", 4097), strings.Repeat("a", (1<<20)+1)} {
		in := verticals.Request{Prompt: text, Metadata: map[string]string{"keep": "yes"}}
		_, err := r.Findings("serial", in)
		require.Error(t, err)
		_, _, err = r.Redact("serial", text)
		require.Error(t, err)
		_, _, err = p.Transform(t.Context(), in)
		require.Error(t, err)
		require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	}
}

func TestProgramStateCapacity(t *testing.T) {
	p := loadExample(t, inventory)
	r, err := p.Program()
	require.NoError(t, err)
	for i := range 1024 {
		require.NoError(t, r.Add("pool", strconv.Itoa(i)))
	}
	require.NoError(t, r.Add("pool", "0"))
	require.Error(t, r.Add("pool", "extra"))
	require.NoError(t, r.Remove("pool", "0"))
	require.Error(t, r.Add("pool", strings.Repeat("x", 513)))
}
