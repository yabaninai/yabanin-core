package cli

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPolicyCompressorTTLReachesNativeMessagesProvider(t *testing.T) {
	for _, ttl := range []string{"5m", "1h"} {
		t.Run(ttl, func(t *testing.T) {
			up := newPolicyUpstream(t)
			gw := nativeMessagesGateway(t, up.srv.URL)
			compress := "  - id: hint\n    mutator: builtin/compress\n    params:\n      ttl: " + ttl + "\n"
			redact := r011RedactStep("badge", "badge-[0-9]+")
			gw.policyRuntime = composedRuntime(t, "org-a", "messages", policyStepsYAML(compress, redact))
			body := `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"badge-123"}]}`
			rec := postMessagesForOrg(t, gw, body, "org-a")

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1, "the request is forwarded exactly once")
			var forwarded struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal([]byte(sent[0]), &forwarded))
			require.Len(t, forwarded.Messages, 1)
			require.JSONEq(t,
				`[{"cache_control":{"type":"ephemeral","ttl":"`+ttl+`"},"text":"[REDACTED:badge:1]","type":"text"}]`,
				string(forwarded.Messages[0].Content),
			)
			require.NotContains(t, sent[0], "badge-123", "the provider must only receive independently expected masked text")
		})
	}
}
