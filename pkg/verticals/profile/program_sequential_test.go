package profile_test

import (
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

const fiveRules = `{"id":"number","pattern":"\\d{3}-\\d{2}-\\d{4}","replacement":"[N]"},{"id":"email","pattern":"[a-z]+@example\\.test","replacement":"[E]"},{"id":"whole","pattern":"bluebird","replacement":"[W]"},{"id":"part","pattern":"bird","replacement":"[P]"},{"id":"color","pattern":"blue","replacement":"[C]"}`

func sequentialDoc() string {
	before, rest, _ := strings.Cut(inventory, `"rules":[`)
	_, after, _ := strings.Cut(rest, `]}}`)
	return strings.Replace(before+`"rules":[`+fiveRules+`]}}`+after, `"effect":"mandatory"`, `"effect":"mandatory","conflict":"sequential"`, 1)
}

func TestSequentialMandatoryRewrite(t *testing.T) {
	p := loadExample(t, sequentialDoc())
	_, out, err := p.Transform(t.Context(), verticals.Request{Prompt: "123-45-6789 bluebird@example.test bluebird bird blue"})
	require.NoError(t, err)
	require.Equal(t, "[N] [E] [W] [P] [C]", out.Prompt)
	require.Equal(t, "10", out.Metadata["serials"])
}

func TestSequentialReplacementAdmission(t *testing.T) {
	for _, replacement := range []string{"", "bird", "bluebird"} {
		rejectVariant(t, sequentialDoc(), `"replacement":"[N]"`, `"replacement":"`+replacement+`"`)
	}
	rejectVariant(t, sequentialDoc(), `"sequential"`, `"disjoint"`)
	rejectVariant(t, sequentialDoc(), `"mandatory"`, `"advisory"`)
}

func TestSequentialBoundaryResidual(t *testing.T) {
	p := loadExample(t, strings.Replace(sequentialDoc(), `"replacement":"[N]"`, `"replacement":"bi"`, 1))
	_, out, err := p.Transform(t.Context(), verticals.Request{Prompt: "123-45-6789rd"})
	require.NoError(t, err)
	require.Equal(t, "[P]", out.Prompt)
	p = loadExample(t, strings.Replace(sequentialDoc(), `"replacement":"[C]"`, `"replacement":"bi"`, 1))
	_, out, err = p.Transform(t.Context(), verticals.Request{Prompt: "bluerd"})
	require.ErrorIs(t, err, profile.ErrRedaction)
	require.Empty(t, out.Prompt)
}
