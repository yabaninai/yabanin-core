package retail

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/verticals"
)

func TestRetailMetadataBoundary(t *testing.T) {
	pack := New()
	registry := verticals.NewRegistry()
	require.NoError(t, registry.Register(pack))
	require.NoError(t, registry.EnableFor("store", ID))

	for _, tc := range []struct {
		name, prompt, wantPrompt string
		input, want              map[string]string
	}{
		{
			name:       "all occurrences with one count per matching pattern",
			prompt:     "card 0000-0000-0000-0000 or 0000 0000 0000 0000, other 0000 000000 00000, CVV: 000, CVV 0000, routing # 000000000",
			wantPrompt: "card [REDACTED] or [REDACTED], other [REDACTED], [REDACTED], [REDACTED], [REDACTED]",
			input:      map[string]string{"source": "cart", "card_numbers_found": "old-match"},
			want:       map[string]string{"source": "cart", "pci_detected": "4", "pci_redacted": "true"},
		},
		{
			name:       "new metadata",
			prompt:     "code CVV 000",
			wantPrompt: "code [REDACTED]",
			want:       map[string]string{"pci_detected": "1", "pci_redacted": "true"},
		},
		{
			name:       "clean prompt with a legacy match",
			prompt:     "order 42",
			wantPrompt: "order 42",
			input:      map[string]string{"card_numbers_found": "old-match", "source": "catalog", "pci_detected": "stale", "pci_redacted": "true"},
			want:       map[string]string{"source": "catalog"},
		},
		{
			name:       "clean prompt with unrelated data",
			prompt:     "order 43",
			wantPrompt: "order 43",
			input:      map[string]string{"source": "store"},
			want:       map[string]string{"source": "store"},
		},
		{
			name:  "remove the only field",
			input: map[string]string{"card_numbers_found": "old-match"},
			want:  map[string]string{},
		},
		{name: "empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := verticals.Request{OrgID: "store", ModelRequested: "demo", Prompt: tc.prompt, Metadata: maps.Clone(tc.input)}
			_, out, err := pack.Transform(t.Context(), in)
			require.NoError(t, err)
			require.Equal(t, verticals.Response{Model: "demo", Prompt: tc.wantPrompt, Metadata: tc.want}, out)
			checkCallerMetadata(t, in.Metadata, tc.input, out.Metadata)

			_, result, err := registry.PreTransform(t.Context(), in.OrgID, in)
			require.NoError(t, err)
			require.Equal(t, verticals.Request{OrgID: "store", ModelRequested: "demo", Prompt: tc.wantPrompt, Metadata: tc.want}, result)
			checkCallerMetadata(t, in.Metadata, tc.input, result.Metadata)
		})
	}
}

func checkCallerMetadata(t *testing.T, caller, original, output map[string]string) {
	t.Helper()
	require.Equal(t, original, caller)
	if output != nil {
		output["source"] = "changed"
		require.Equal(t, original, caller)
	}
}
