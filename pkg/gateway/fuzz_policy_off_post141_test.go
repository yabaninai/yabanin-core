package cli

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func FuzzPolicyDisabledPassThrough(f *testing.F) {
	f.Add(false)
	f.Add(true)
	f.Fuzz(func(t *testing.T, configured bool) {
		const body = ` {"model":"m","messages":[{"role":"user","content":"hello"}]} `
		var runtime *PolicyRuntime
		if configured {
			runtime = &PolicyRuntime{mode: PolicyModeOff}
		}
		w, r := policyRequest(body)
		got, decisions, ok := testHookGateway(runtime).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
		require.True(t, ok)
		require.Equal(t, body, string(got))
		require.Empty(t, decisions)
		require.Equal(t, http.StatusOK, w.Code)
		require.Empty(t, w.Body.String())
	})
}
