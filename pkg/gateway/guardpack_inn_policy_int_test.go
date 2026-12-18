package cli

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/verticals"
)

const innDenyPolicy = `apiVersion: ypp/v1
kind: Policy
name: inn-screen
mode: enforce
hooks: [pre_upstream]
steps:
  - id: national
    detector: builtin/national-pii
    params:
      action: deny
`

// Vertical transforms run after guard admission and before pre_upstream.
type innPolicySwitch struct {
	rt04MaskVertical
	activate func()
}

func (v *innPolicySwitch) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	v.activate()
	return v.rt04MaskVertical.Transform(ctx, in)
}

type innPolicyProbe struct {
	*inventoryStand
	policy adminstore.PolicyPipeline
	events func() []*eventpub.Event
}

func (s *innPolicyProbe) decision(t *testing.T, from int, sample string) policyDecision {
	t.Helper()
	var decisions []policyDecision
	for _, event := range s.events()[from:] {
		if event.OrgID != s.policy.OrgID || event.Policy == "" {
			continue
		}
		raw := jsontext.Value(event.Policy)
		require.NoError(t, raw.Canonicalize())
		if strings.Contains(string(raw), sample) {
			t.Fatal("raw identifier in policy decision")
		}
		var batch []policyDecision
		require.NoError(t, json.Unmarshal(raw, &batch))
		decisions = append(decisions, batch...)
	}
	require.Len(t, decisions, 1)
	decision := decisions[0]
	require.Equal(t, s.policy.ID, decision.PolicyID)
	require.Equal(t, "pre_upstream", decision.Hook)
	require.Equal(t, "enforce", decision.Mode)
	return decision
}

func (s *innPolicyProbe) request(t *testing.T, sample string, status int) {
	t.Helper()
	before, from := s.receiver.count(), len(s.events())
	body := fmt.Sprintf(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":%q}]}`, sample)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-Org-Id", s.policy.OrgID)
	w := httptest.NewRecorder()
	s.gateway.chatCompletions(w, r)
	require.Equal(t, status, w.Code)
	if strings.Contains(w.Body.String(), sample) {
		t.Fatal("gateway echoed a raw identifier")
	}
	decision := s.decision(t, from, sample)
	if status == http.StatusBadRequest {
		require.Equal(t, before, s.receiver.count())
		var reply struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
		require.Equal(t, "content_policy_violation", reply.Error.Code)
		require.Equal(t, "deny", decision.AppliedAction)
		require.Len(t, decision.Findings, 1)
		require.Equal(t, "national", decision.Findings[0].Step)
		require.Equal(t, "innsnils", decision.Findings[0].Category)
		return
	}
	require.Equal(t, "allow", decision.AppliedAction)
	require.Empty(t, decision.Findings)
	require.Equal(t, before+1, s.receiver.count())
	var sent struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(s.receiver.last()), &sent))
	if len(sent.Messages) != 1 || sent.Messages[0].Content != sample {
		t.Fatal("provider did not receive the unmodified allowed prompt")
	}
}

func TestSignedINN12PolicySnapshot_Integration(t *testing.T) {
	pool, root := startupPolicyPool(t), t.TempDir()
	key, public := signingKeyFixture(t)
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{weightedKeyID: public})
	require.NoError(t, err)
	first := signINNRevision(t, root, key, "1")
	second := signINNRevision(t, root, key, "2")
	pinned, err := guardhooks.WithReplacementPins(verifier, first.digest+","+second.digest)
	require.NoError(t, err)
	stand := startInventoryStand(t, pool, root, pinned)

	store := adminstore.New(pool, testLogger(), nil)
	org, err := store.CreateOrganization(t.Context(), "INN policy", "inn-"+uuid.NewString())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.DeleteOrganization(context.WithoutCancel(t.Context()), org.ID)) })
	policy := seedR018OrgPolicy(t, t.Context(), store, org.ID, "inn-screen", innDenyPolicy, chatAttachment(1))
	probe := innPolicyProbe{inventoryStand: stand, policy: policy, events: captureEvents(t)}
	gw := stand.gateway
	gw.policyRuntime = newTestRuntime(t, store, nil, PolicyModeEnforce)
	// Only the policy may block. Admission must leave the original prompt intact.
	gw.guardHooks = guardhooks.New(guardhooks.ModeLog)
	gw.guardWatch = newGuardPackWatcher(stand.durable.Policy, testLogger(), guardhooks.ModeLog, root, gw.guardHooks, pinned)
	stand.post(t, "activate", innActivation(first, 0), http.StatusOK)
	gw.guardWatch.probeOnce(t.Context())
	require.Equal(t, "ru@1", gw.guardWatch.appliedVersion())
	probe.request(t, innLegacyOnly, http.StatusBadRequest)

	change := &innPolicySwitch{activate: sync.OnceFunc(func() {
		stand.post(t, "activate", innActivation(second, 1), http.StatusOK)
		gw.guardWatch.probeOnce(t.Context())
		require.Equal(t, "ru@2", gw.guardWatch.appliedVersion())
	})}
	gw.verticalReg = verticals.NewRegistry()
	require.NoError(t, gw.verticalReg.Register(change))
	require.NoError(t, gw.verticalReg.EnableFor(org.ID, change.ID()))
	probe.request(t, innCorrectedOnly, http.StatusOK)
	require.Equal(t, "ru@2", gw.guardWatch.appliedVersion())
	probe.request(t, innCorrectedOnly, http.StatusBadRequest)
	probe.request(t, innLegacyOnly, http.StatusOK)
	probe.request(t, innMutated, http.StatusOK)
	probe.request(t, innTen, http.StatusBadRequest)

	stand.post(t, "rollback", `{"expected_revision":2}`, http.StatusOK)
	gw.guardWatch.probeOnce(t.Context())
	require.Equal(t, "ru@1", gw.guardWatch.appliedVersion())
	probe.request(t, innLegacyOnly, http.StatusBadRequest)
	probe.request(t, innCorrectedOnly, http.StatusOK)
}
