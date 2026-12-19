package profile_test

import (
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
