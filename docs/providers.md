# Provider Integration Guide

## Overview

Yabanin abstracts upstream LLM APIs behind the `provider.Provider` interface (`pkg/provider/provider.go`). The interface has six methods:

| Method | Purpose |
|---|---|
| `Name()` | Canonical identifier (`"openai"`, `"anthropic"`, `"openai-compat"`) |
| `Path(stream bool)` | HTTP endpoint path (`/v1/chat/completions` or `/v1/messages`) |
| `PrepareRequest(ctx, baseURL, path, body, apiKey, stream)` | Sets URL, headers (Auth, version, beta), content-type |
| `TranslateRequest(openaiBody)` | OpenAI JSON → provider-native schema |
| `TranslateResponse(providerBody)` | Provider-native JSON → OpenAI ChatCompletion shape |
| `ParseUsage(respBody)` | Extracts prompt/completion/cache tokens |

Streaming uses the separate `StreamHandler` interface in
`pkg/provider/stream.go`; its factory selects translation or passthrough.
It is not a seventh method on `Provider`.

### Chat usage provenance

`provider` means both input and output counts were explicitly reported as
JSON integers (zero is valid) and fit the request-log signed 32-bit columns.
Cache counts and the input total after any cache fold must also fit those
columns; the separate wire total may exceed that range. Decimal and exponent
spellings such as `1.0` and `1e3` are not integer counts.

A non-streaming response reporting a hostile numeric value is never billed
from lenient defaults: a negative input, output, cache-read or
cache-creation count, or a cache fold whose sum with the input count
overflows the signed 64-bit input range, is mirrored verbatim with source
`provider`, and the terminal accounting gate refuses the completion
(`accounting_commit_failed`, HTTP 500, `X-Should-Retry: false`, no
published completion). Streams keep the lenient rule below: a hostile or
out-of-range update only invalidates the running sample, and positive
counts beyond the 32-bit columns stay unmeasured on both paths.

Streaming updates can report the two counts separately. An omitted usage
member does not clear previous counts; a null, an empty usage object, or an
invalid usage update does. A later update re-reports each primary count
authoritatively — an explicit zero replaces an earlier value and the last
complete snapshot wins. The cumulative cache-read and cache-creation
counters follow the update shape: an update that merges into the running
sample (Anthropic, Bedrock) ignores an explicit zero so it cannot erase
cache usage already observed, while a complete snapshot (OpenAI-compatible,
Vertex — both primary counts re-reported) is authoritative for every count
it carries or omits, cache counters included. A compact
usage-only chunk (a single `data:{...}` line with no choices) is relayed
verbatim but cannot establish a measurement; a malformed one still
invalidates previously reported counts. Unavailable usage is not a measured
zero: the existing OpenAI-compatible stream estimate is marked `estimated`,
and paths without an estimate use `none`. Translated responses keep
delivering content when usage is invalid; any emitted usage-only chunk
carries `usage: null` rather than fabricated counts, and translated
non-streaming responses omit `usage` entirely when no measurement exists.
Native and OpenAI-compatible passthrough do not rewrite the upstream body.
For compatibility, non-streaming OpenAI-compatible responses with a
wrong-typed cache detail — numeric or otherwise — can retain validated
input/output counts without granting cache credit; null cache counts still
make the sample unavailable, a negative cache count is hostile and follows
the refusal rule above, and a streaming chunk with an invalid cache detail
clears reported counts. Vertex `usageMetadata` without
`candidatesTokenCount` is never a measurement (Gemini omits that member
mid-generation), even when prompt and total counts are present.

The adapter factory (`pkg/provider/factory.go`) resolves provider names at runtime via `New(name)`. The upstream pool (`pkg/upstream/pool.go`) creates one `*Client` per `(provider, URL)` pair, each carrying its own adapter.

### Z.AI GLM Coding Plan (`zai-coding`)

OpenAI-compatible Coding Plan adapter pinned to `https://api.z.ai/api/coding/paas/v4`. Enable with `YABANIN_ZAI_CODING_ENABLED=true`. Register models such as `glm-5.3` with `provider: zai-coding`; `upstream_url` is ignored so quota cannot leak to a PAYG or arbitrary host. Feature flag is off by default. OpenCode example: <a href="/examples/opencode.json">examples/opencode.json</a>.

---

## Adding a new provider

1. **Create the adapter** — `pkg/provider/<name>.go` implementing `Provider` with all 6 methods.
2. **Register in factory** — add a case in `New(name)` → returns your adapter.
3. **Update DB constraint** — run a migration adding the new type to `chk_provider`.
4. **Check registration surfaces** — the model CRUD carries a `provider` field, but supported-name validation and UI provider options may also need updates. Check model and BYOK validation as well as the adapter factory.
5. **Write tests** — TranslateRequest, TranslateResponse, ParseUsage, StreamHandler for every event type.
6. **Integration test** — end-to-end via `pkg/testutil/mock<name>` (see below).
7. **Add pricing** — extend `pkg/pricing/pricing.go` table with `"provider:model"` keys.

---

## Translation patterns

### System message handling

| Provider | System location |
|---|---|
| OpenAI | Inside `messages[]` as `{role:"system", content:"..."}` |
| Anthropic | Top-level `system` field (string or array with cache_control) |
| Gemini | `systemInstruction: {parts:[...]}` in request body |

### Tool format

| Provider | Schema field | Function declaration |
|---|---|---|
| OpenAI | `parameters` (JSON Schema) | `function` inside `tools[]` |
| Anthropic | `input_schema` (JSON Schema) | `input_schema` + `name`/`description` in `tools[]` |
| Gemini | N/A | `functionDeclarations[]` in contents |

### Streaming event mapping

| Provider | Native Event | OpenAI chunk equivalent |
|---|---|---|
| Anthropic | `message_start` | `{choices:[{delta:{role:"assistant", content:""}}]}` |
| Anthropic | `content_block_delta` (text) | `{choices:[{delta:{content:"..."}}]}` |
| Anthropic | `message_stop` | `data: [DONE]\n\n` |
| Anthropic | `error` | error event with message |

---

## Testing checklist for new provider

- [ ] **TranslateRequest** covers: system, multi-turn conversation, tool use, structured content, cache_control blocks
- [ ] **TranslateResponse**: single choice, multi-choice (if supported), usage section
- [ ] **ParseUsage**: prompt_tokens, completion_tokens, total, cache_read, cache_creation — all accounted
- [ ] **StreamHandler**: every native event type translated to OpenAI SSE chunks + `[DONE]` termination
- [ ] **Integration test** with mock server (`pkg/testutil/mock<name>`) — end-to-end 200 response through gateway
- [ ] **Integration error mapping**: 4xx errors → proper OpenAI error shape with `error.message` and `error.type`
- [ ] **Health probe**: the provider's `/health` or `/v1/models` endpoint is a valid health-check target
- [ ] **Pricing table** updated in `pkg/pricing/pricing.go` with current per-million-token rates

---

## Mock server pattern

Use `pkg/testutil/mockopenai` or `pkg/testutil/mockanthropic` for integration tests:

The following adapter test performs an actual HTTP request against the mock.
It tests request preparation and authentication, not the gateway's routing,
SSRF, retries or organization isolation; those need gateway-level tests.

```go
package provider_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/testutil/mockopenai"
)

func TestOpenAIRequestExample(t *testing.T) {
	mock := mockopenai.New()
	mock.SetResponse(http.StatusOK,
		`{"id":"test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	server := httptest.NewServer(mock)
	defer server.Close()

	adapter, err := provider.New("openai")
	if err != nil {
		t.Fatal(err)
	}
	request, err := adapter.PrepareRequest(context.Background(), server.URL,
		adapter.Path(false),
		[]byte(`{"model":"test-model","messages":[{"role":"user","content":"ping"}]}`),
		"test-provider-key", false)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	requests := mock.Requests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	if requests[0].Header.Get("Authorization") != "Bearer test-provider-key" {
		t.Fatal("unexpected authorization scheme or credential")
	}
}
```

For retries, configure `FailFirstN(2, 429, "rate limited")` before sending
requests through the retrying client. The mock itself does not retry.
For streaming, use `SetStreamMode(true)` and a body with real newline
characters, valid JSON chunks and a terminal `[DONE]` event.

The same pattern applies to `mockanthropic` — use `MessagesJSON()` or `MessagesJSONWithCache()` for response bodies.

---

## Prompt caching

For providers that support prompt caching (Anthropic):
- The adapter detects `"cache_control"` keys in message content blocks
- When present, the `anthropic-beta: prompt-caching-2024-07-31` header is automatically added by `PrepareRequest`
- Cache tokens are parsed in `ParseUsage` and billed separately via `ComputeCost` in `pkg/pricing/`

## Verified text chat for an organization

This optional mode serves only organization models that have passed a live
credential check. It is off by default. Deploy the
same configuration on the admin service and all gateways. Use a separate
installation for initial evaluation. Keep legacy clients on their existing
installation until their routes and required capabilities have been checked.
Mixed gateway versions or different endpoint settings are unsupported.

In verified mode a policy `llm_judge` step returns a local error before
model or credential lookup. The policy engine applies the configured
`on_error` action. The default `fail_closed` denies the request. Review these
policies before enabling this mode. No judge request reaches a provider.

1. Connect every instance to the same primary PostgreSQL database. Configure
   the same external `YABANIN_ENCRYPTION_KEY` on the admin service and gateways.
   Enable `YABANIN_VERIFIED_CHAT_ONLY=true` and use organization-scoped API keys.
2. For Z.AI, set `YABANIN_ZAI_CODING_ENABLED=true` and register the official
   base URL `https://api.z.ai/api/coding/paas/v4`. For `openai`, `openai-compat`
   or `anthropic`, configure exact HTTPS base URLs in `gateway.allowed_upstreams`.
   Set `YABANIN_CONFIG` to the same file on the admin service and gateways.
   Without an explicit path, each uses `config.yaml` in its working directory
   if present. With an empty list, only `gateway.provider` (defaulting to
   `YABANIN_PROVIDER_ADDR`) is eligible for those adapters. In verified mode
   the admin service reads only these destination settings from the file. It
   fails to start if the selected file cannot be loaded, explicitly disables
   verified chat or includes a malformed upstream base URL. With no listed
   upstreams, the admin service validates the fallback even without a file.
   Set it to a full URL; the default `localhost:8081` is not a verified chat URL.
   Use exact URLs without host wildcards, surrounding whitespace, or query
   and fragment delimiters (`?` and `#`). The file alone cannot enable
   registration on the admin service.
   HTTP is limited to numeric loopback addresses for local fixtures.
   Redirects are refused. Adding a new approved provider origin requires a
   configuration rollout. Model changes on an existing origin do not.
3. As root, open organization settings, select the organization and open
   **Provider keys**. In **Verified chat models**, enter the exact model ID,
   provider, approved base URL and key. Confirm the target and the organization.
   Verification sends one potentially billable text prompt. The normalized
   reply must contain the exact ID and a nonempty assistant message. Discovery
   results never authorize traffic. A failed probe leaves the old route intact.
   A chat probe does not verify data residency. A new or replaced binding
   uses `GLOBAL`, so a policy requiring a specific region may reject it.
   Reloading a changed route discards any unsaved provider, URL and key.
4. With a scoped client key check `GET /v1/models`, `GET /v1/models/{id}` and
   `POST /v1/chat/completions`. Supply `model` and text-only `messages` with
   user, system or assistant roles. Optional fields are `max_tokens`,
   `temperature`, `top_p` and `stream: false`. Other inference APIs, tools,
   multimodal content and streaming are unavailable in this mode. Automatic
   rerouting, retries, response caching, evaluation and shadow calls are off.
   Existing access, residency, credit and accounting checks still apply.
5. Replacing the key or endpoint requires another probe. Disable stops new
   admissions and retains a revision. To restore a previous route, submit
   its exact provider, URL and key against the current revision and verify it
   again. Disable all verified routes before reverting to legacy mode or
   resetting the schema with the baseline down migration. Back up the database
   before such a reset.

### Root API

Use the existing authenticated admin session and CSRF protection. Bind
`X-Yabanin-Org-Id` to the organization UUID in the path. Send a nonsecret
`X-Audit-Reason` for changes. The collection is
`/api/orgs/{id}/verified-chat-models`.

- GET returns `available` and, when enabled, `data` with the organization
  model metadata, `key_version`, `enabled` and optional `chat_verified_at`.
  A row without a verification timestamp cannot serve verified text chat.
  Read responses omit credentials and may show the last four characters.
- POST accepts `model_name`, `provider`, `upstream_url`, `upstream_api_key`
  and integer `revision`. Use zero to create, or the observed `key_version`
  to replace. Keep secrets out of URLs, shell history and logs.
- DELETE `/{name}?revision=N` relative to the collection disables a verified
  route. Both mutations return the resulting `revision`. Reload on 409.
  A rejected probe or destination returns 422. Registry failure returns 503.
  Successful mutations and failed probes use the `org_chat_model` audit resource.

Each list, detail, resolution and final provider attempt reads the primary.
The propagation bound is the first new request after commit on each gateway,
with zero cache TTL. An already admitted upstream call can finish. This is
a consistency guarantee independent of response latency. Existing exact
global aliases require an enabled global target and a verified target of the
same name for this organization. A local name, including a disabled one,
takes precedence. Wildcard aliases and automatic model selection are excluded.
