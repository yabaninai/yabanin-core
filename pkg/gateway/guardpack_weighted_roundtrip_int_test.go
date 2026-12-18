package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

const (
	weightedKeyID  = "inventory-test"
	firstCode      = "12340"
	secondCode     = "12341"
	weightedPrompt = "Ω " + firstCode + " " + secondCode
	firstMasked    = "Ω [REDACTED_SECRET] " + secondCode
	secondMasked   = "Ω " + firstCode + " [REDACTED_SECRET]"
)

func signInventoryPack(t *testing.T, root, id string, key ed25519.PrivateKey, weight int) string {
	t.Helper()
	rules := fmt.Sprintf(`{"rules":[{"rule_id":"inventory","rule_version":"1","category":"secret","pattern":"\\b[0-9]{5}\\b",`+
		`"weighted_digits":[{"weights":[%d,1,7,9],"modulus":13,"remainder":10}]}]}`, weight)
	manifest := guardhooks.PackManifest{
		SchemaVersion: guardhooks.WeightedPackManifestVersion, RuntimeAPI: guardhooks.RuntimeVersion,
		PackID: id, PackVersion: "1",
	}
	return signStandPack(t, filepath.Join(root, id), key, manifest, []byte(rules)).manifestHash
}

type signedStandPack struct {
	version, manifestHash, digest string
}

func signStandPack(t *testing.T, dir string, key ed25519.PrivateKey, manifest guardhooks.PackManifest, rules []byte) signedStandPack {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	manifest.Files = []guardhooks.PackFile{{Path: "detector.json", SHA256: fmt.Sprintf("%x", sha256.Sum256(rules))}}
	payload, err := json.Marshal(manifest)
	require.NoError(t, err)
	manifest.Signature = &guardhooks.Signature{
		KeyID: weightedKeyID, Version: guardhooks.SignatureVersionV1,
		Algorithm: guardhooks.SignatureAlgorithmEd25519,
		Value:     base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload)),
	}
	signed, err := json.Marshal(manifest)
	require.NoError(t, err)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	require.NoError(t, root.WriteFile("detector.json", rules, 0o600))
	require.NoError(t, root.WriteFile("manifest.json", signed, 0o600))
	return signedStandPack{
		version: manifest.PackVersion, manifestHash: fmt.Sprintf("%x", sha256.Sum256(signed)),
		digest: fmt.Sprintf("%x", sha256.Sum256(payload)),
	}
}

type inventoryStand struct {
	admin    http.Handler
	operator *http.Cookie
	durable  GuardPackDurable
	gateway  *gateway
	receiver *rt04Capture
}

func startInventoryStand(t *testing.T, pool *pgxpool.Pool, root string, verifier guardhooks.SignatureVerifier) *inventoryStand {
	t.Helper()
	log := testLogger()
	durable, err := HydrateGuardPackLifecycle(t.Context(), pool, log, guardhooks.ModeRedact, root, verifier)
	require.NoError(t, err)
	store := adminstore.New(pool, log, nil)
	secret := rand.Text() + rand.Text()
	admin := handlers.New(store, secret, "", nil)
	reload := func(ctx context.Context) (*guardhooks.PackLifecycle, error) {
		fresh, err := HydrateGuardPackLifecycle(ctx, pool, log, guardhooks.ModeRedact, root, verifier)
		return fresh.Lifecycle, err
	}
	admin.SetGuardPackHandlers(handlers.NewGuardPackHandlers(root, durable.Lifecycle, durable.Policy, verifier).WithReload(reload))

	receiver := &rt04Capture{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receiver.add(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(completeResp("gpt-4o-mini"))
	}))
	t.Cleanup(upstream.Close)
	gw := rt04Gateway(upstream.URL, guardhooks.ModeRedact, nil)
	gw.guardWatch = newGuardPackWatcher(durable.Policy, log, guardhooks.ModeRedact, root, nil, verifier)
	return &inventoryStand{
		admin: admin.SetupRouter(), operator: chatUser(t, store, secret, true),
		durable: durable, gateway: gw, receiver: receiver,
	}
}

func (s *inventoryStand) post(t *testing.T, action, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/guard-packs/"+action, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(s.operator)
	req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: "test-csrf", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	req.Header.Set("X-CSRF-Token", "test-csrf")
	w := httptest.NewRecorder()
	s.admin.ServeHTTP(w, req)
	require.Equal(t, want, w.Code, "guard pack %s", action)
	return w.Body.Bytes()
}

func (s *inventoryStand) review(t *testing.T, id, hash string, revision int) string {
	t.Helper()
	var review struct {
		Manifest string `json:"manifest_sha256"`
	}
	body := fmt.Sprintf(`{"pack_id":%q,"version":"1"}`, id)
	require.NoError(t, json.Unmarshal(s.post(t, "validate", body, http.StatusOK), &review))
	require.Equal(t, hash, review.Manifest)
	return fmt.Sprintf(`{"pack_id":%q,"version":"1","expected_revision":%d,"expected_manifest_sha256":%q}`, id, revision, review.Manifest)
}

func (s *inventoryStand) check(t *testing.T, want guardhooks.PackRevision, text string) policystore.GuardPackState {
	t.Helper()
	return s.checkEgress(t, want, weightedPrompt, text, firstCode, secondCode)
}

func (s *inventoryStand) checkEgress(t *testing.T, want guardhooks.PackRevision, prompt, text string, codes ...string) policystore.GuardPackState {
	t.Helper()
	state, err := s.durable.Policy.ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.Equal(t, want, state.Selection())
	require.Equal(t, want.ManifestSHA256, s.durable.Lifecycle.ActiveHook().ManifestSHA256())
	s.gateway.guardWatch.probeOnce(t.Context())
	require.Equal(t, want.Version, s.gateway.guardWatch.appliedVersion())

	before := s.receiver.count()
	body := fmt.Sprintf(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":%q}]}`, prompt)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-Org-Id", "org-1")
	w := httptest.NewRecorder()
	s.gateway.chatCompletions(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, before+1, s.receiver.count())
	var sent struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	raw := jsontext.Value(s.receiver.last())
	if err := raw.Canonicalize(); err != nil {
		t.Fatalf("invalid upstream JSON at revision %d", want.Revision)
	}
	for _, code := range codes {
		if !strings.Contains(text, code) && strings.Contains(string(raw), code) {
			t.Fatalf("masked code reached upstream at revision %d", want.Revision)
		}
	}
	require.NoError(t, json.Unmarshal(raw, &sent))
	require.Len(t, sent.Messages, 1)
	if sent.Messages[0].Content != text {
		t.Fatalf("unexpected masked region at revision %d", want.Revision)
	}
	return state
}

func TestSignedWeightedGuardPackRoundTrip_Integration(t *testing.T) {
	pool, root := startupPolicyPool(t), t.TempDir()
	key, public := signingKeyFixture(t)
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{weightedKeyID: public})
	require.NoError(t, err)
	first := signInventoryPack(t, root, "first", key, 3)
	second := signInventoryPack(t, root, "second", key, 4)
	stand := startInventoryStand(t, pool, root, verifier)
	builtin := guardhooks.PackRevision{Version: "core"}
	initial := stand.check(t, builtin, weightedPrompt)

	signInventoryPack(t, root, "invalid", key, -1)
	invalid := stand.post(t, "validate", `{"pack_id":"invalid","version":"1"}`, http.StatusConflict)
	require.Contains(t, string(invalid), "digit check step 1: weight must be between 0 and 255")
	require.Empty(t, stand.durable.Lifecycle.StagedVersion())
	require.Equal(t, initial, stand.check(t, builtin, weightedPrompt))

	approval := stand.review(t, "first", first, 0)
	changed := signInventoryPack(t, root, "first", key, 4)
	require.NotEqual(t, first, changed)
	stand.review(t, "first", changed, 0)
	refusal := stand.post(t, "activate", approval, http.StatusConflict)
	require.Contains(t, string(refusal), "guard pack changed since validation")
	require.Equal(t, initial, stand.check(t, builtin, weightedPrompt))

	require.Equal(t, first, signInventoryPack(t, root, "first", key, 3))
	stand.post(t, "activate", stand.review(t, "first", first, 0), http.StatusOK)
	one := guardhooks.PackRevision{Version: "first@1", Revision: 1, ManifestSHA256: first}
	stand.check(t, one, firstMasked)
	stand.post(t, "activate", stand.review(t, "second", second, 1), http.StatusOK)
	two := guardhooks.PackRevision{Version: "second@1", Revision: 2, ManifestSHA256: second}
	saved := stand.check(t, two, secondMasked)
	require.Equal(t, first, saved.PreviousManifestSHA256)

	restarted := startInventoryStand(t, pool, root, verifier)
	require.Equal(t, saved, restarted.check(t, two, secondMasked))
	restarted.post(t, "rollback", `{"expected_revision":2}`, http.StatusOK)
	restored := restarted.check(t, guardhooks.PackRevision{Version: "first@1", Revision: 3, ManifestSHA256: first}, firstMasked)
	require.Equal(t, second, restored.PreviousManifestSHA256)
}
