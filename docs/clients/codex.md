# Codex

Point Codex at the gateway Responses API. This page is the client contract:
what the gateway supports, what it refuses, and what it discloses.

Verification scope: a mock Codex CLI end-to-end run
(`TestResponses_CodexCLI_MockE2E`) plus a real codex-cli binary e2e —
verified 0.166.0 (2026-11-03) and re-verified 0.167.0 (2026-11-09,
request-order capture; the suite pins 0.167.0 for the tools, unsupported-tool
and cancel scenarios) — against a local mock upstream; see the
[compatibility matrix](../compatibility.md). The real-binary evidence covers
the translated route. Native forwarding is verified by gateway-level
fixtures only; a real-binary run on the native route is recorded as
unverified. A paid-upstream live run is not covered by either.

## Config

`~/.codex/config.toml`:

```toml
model_provider = "yabanin"
model = "YOUR_REGISTERED_MODEL"

[model_providers.yabanin]
name = "Yabanin"
base_url = "https://gateway.example.internal/v1"
env_key = "YABANIN_API_KEY"
wire_api = "responses"
```

Replace `YOUR_REGISTERED_MODEL` with a model enabled for your organization
and replace the example hostname with your gateway. The quickstart gateway URL
is `http://127.0.0.1:8082/v1`; its `mock-model` can exercise request plumbing but
is not a capable coding model. Put the top-level `model_provider` and `model`
settings before any TOML table. Defining a provider table alone does not select
it. Preserve unrelated existing configuration.

Read the gateway key into the environment without storing it in this file or
as a literal command in shell history:

```bash
read -r -s -p "Gateway API key: " YABANIN_API_KEY
printf '\n'
export YABANIN_API_KEY
```

The gateway also renders this file on request: `yb client-config --client
codex --base-url <gateway-url>` produces the same provider block (plus an
`env_http_headers` line naming `YABANIN_LABELS`) with either `env_key` or a
helper `auth.command`; the rendered output never contains key material.

## Endpoint and route selection

`POST /v1/responses`. The gateway selects between two routes:

- **Native forwarding**: the request body is forwarded unchanged to the
  provider's `/v1/responses`, and the reply (JSON or SSE) is relayed back
  unchanged. This route requires all of: the model resolves to a provider
  listed in the gateway's native-Responses provider list (default: `openai`;
  operators extend it with `YABANIN_RESPONSES_NATIVE_PROVIDERS`), and the
  organization carries no deny tool policy.
- **Translated**: the Responses request is translated to a chat-completions
  request and the reply is recomposed as a Responses response. All other
  models ride this route, including orgs with a deny tool policy.

The route is not separately announced on the response. On the translated
route, fidelity loss is disclosed per field in the comma-separated
`X-Yabanin-Unsupported` response header (capped at 1024 bytes). The header
names only these tokens:

- `reasoning` — a non-null `reasoning.effort` is never forwarded.
- `text.verbosity`
- `tool:<type>` — a tool whose `type` is neither `function` nor `custom`.
- `input:<type>` — an input item or content part of an unhandled type; an
  `input` that is neither a string nor an array is announced as `input`.
- `tool_choice` — a value that is not `auto`, `none`, `required` or a named
  `function`/`custom` choice; the request proceeds as `auto`.
- `tool_output_non_text` — a tool output that is not a plain string;
  non-text parts become `[non-text tool output omitted]`.
- `<unknown key>` — an unrecognised top-level request field, named by its
  own key.

The disclosure is not complete. The translated route also drops the
following without any header entry:

- `reasoning` items resent in `input` (Codex's encrypted-reasoning resend):
  always stripped, because a chat-completions upstream cannot carry them.
- `reasoning.summary` when `reasoning.effort` is absent or null.
- an unknown `text.format.type`: only `text`, `json_object` and
  `json_schema` are translated; any other value is ignored.
- recognised top-level fields that are not forwarded: `store`, `include`,
  `truncation`, `service_tier`, `max_tool_calls`, `top_logprobs` and
  `stream_options`; `metadata` is echoed in the response but not sent
  upstream.
- a malformed optional value (`prompt_cache_key`, `stream`, `user`,
  `reasoning`): treated as absent.

A translated response that dropped nothing is wire-compatible with a native
one.

## Translated-route refusals

The translation refuses, with 400 and an `invalid_request_error` envelope,
what it cannot carry. Here empty means `null`, `""`, `{}` or `[]`; an absent
field is not checked.

- `conversation` that is not empty (`conversation_not_supported`).
- `prompt` that is not empty (`prompt_templates_not_supported`).
- An `input` item of type `item_reference`
  (`item_reference_not_supported`).
- An `input_file` content part (`input_file_not_supported`).
- An `input_audio` content part (`input_audio_not_supported`).
- An `input_image` content part that carries `file_id` without `image_url`
  (`input_image_file_id_not_supported`).

These are checked after route selection, so the native route forwards the
same fields unchanged. `background` is refused the same way (see
Statelessness below). `previous_response_id` is different: it is refused on
both routes, before route selection.

## Statelessness

The gateway keeps no response state on any path.

- `previous_response_id` is refused with 400 on both routes, for any
  non-empty value, before any upstream call: Codex's full-history resend
  (`store=false`) is the supported flow. Send the whole conversation in
  `input` every turn.
- Requests are served synchronously. There is no route to retrieve or cancel
  a response after the fact (`GET /v1/responses/{id}` and
  `POST /v1/responses/{id}/cancel` do not exist on the gateway). Do not set
  `background: true`: the translated route refuses it with 400
  (`background_not_supported`); the native route forwards the field
  unchanged and leaves it to the provider.

## Streaming terminal states

A streamed response ends with exactly one terminal event:
`response.completed` or `response.incomplete` (success), or
`response.failed` (failure). On the native route that terminal is the
provider's own event, relayed unchanged: the gateway appends nothing after
it and ignores any trailing bytes the provider sends after it. On the
translated route the gateway composes the terminal itself from the
chat-completions stream: the finish reason maps to `response.completed`,
except `length`, which becomes `response.incomplete` with the reason
`max_output_tokens`; an in-band upstream error becomes `response.failed`.

If the upstream stream breaks before the client has received any terminal,
the gateway closes the stream with an appended `response.failed` event,
records the request as failed, and charges nothing for the interrupted
stream. Once a terminal has been delivered to the client it is authoritative:
a later transport error cannot retroactively fail the response. A stream that
ends cleanly without a terminal event — an upstream defect — is currently
settled as success on the native route; the translated route composes its
terminal itself and cannot lose it.

A client hangup (SIGINT) is honest: the CLI exits, and the gateway settles
exactly one terminal event while tearing the upstream relay down. The native
route bills the consumed prefix; the translated route records a failure
without a charge. The translated-route hangup is verified on 0.166.0/0.167.0;
the native-route settlement is covered by gateway fixtures only.

## Model discovery

`GET /v1/models` and `GET /v1/models/{id}` list the registry's enabled
models and model aliases in the OpenAI-compatible shape (`id`, `object`,
`created`, `owned_by`). The list is already filtered for the calling key:
when a model whitelist entry exists, a key-scoped entry decides first and a
team-scoped entry second, and a model with neither entry is allowed. An
alias is checked on its target model. `GET /v1/models/{id}` answers 404 for
an id outside that filtered list. The listing does not say which models
ride the native route; that depends on the gateway's provider list and org
policy (see above), not on the model entry.

On the translated route, `prompt_cache_key` (Codex's session UUID) becomes
the request's session id, so all turns of one session land on the same
affinity key. This applies only when the request carries no `X-Session-Id`
header — an explicit header wins — and the value is a well-formed id: 1 to
128 characters drawn from letters, digits, `.`, `_`, `:` and `-`, the shape
`X-Yabanin-Task` accepts. Otherwise the field is ignored for affinity and
is not announced.

## Policy compatibility

Organization policy attaches by endpoint: `responses` on the native route,
`chat` on the translated route, which rides the chat-completions relay. A
deny tool policy forces the translated route: the request is served by
translation, with dropped fields announced, rather than forwarded natively.

- Before dispatch, on either route and for JSON and streaming requests
  alike, masking and deny policies run on the request; a deny answers 400
  (`request blocked by organization policy`) and nothing reaches the
  provider.
- After the upstream reply, what runs depends on the route and the mode:

  - Non-streaming JSON, both routes: masking replaces the body the client
    sees; a deny answers 400 (`response blocked by organization policy`,
    code `content_policy_violation`) and the reply is withheld.
  - Translated stream: the stream-stage policies run while frames are
    relayed. A prefix deny ends the stream in band with a `response.failed`
    event (code `policy_aborted`). The response has already begun with 200,
    so this is not an HTTP 400. A final-stage deny arrives after delivery
    and cannot recall bytes: it is recorded as a flag and the stream is not
    cut.
  - Native stream: no post-upstream policy runs. Provider frames are
    relayed as sent, so output masking and output denial are not applied on
    this path; only the pre-dispatch check above covers it. This is a
    current limit.

## Bring your own provider key (BYOK)

Your org admin adds the upstream provider key once in the admin console
(**Settings → Provider keys** — see [BYOK](../byok.md)). When the model routes
through the org credential, the client needs no changes: keep the `yb_…`
gateway key above and the gateway authenticates upstream with the org key.

## Limits

- Auth surface: API-key bearer (`yb_…`) only. The Codex ChatGPT-OAuth login
  (`codex login`) is not supported; configure `env_key` as shown above.
- Wire behavior (0.166.0/0.167.0, verified): every turn sends `store=false`
  and `previous_response_id=null` with a full-history resend; there is no
  config lever to force `previous_response_id` on a custom provider. An
  unsupported tool call the CLI cannot register is fed back verbatim as
  `unsupported call: <name>` and the run completes with the limitation
  reported.
- Native route: provider replies are forwarded with their status and a
  small pass-through header set (`Content-Type`, `Retry-After`,
  `X-Request-Id`) — non-`2xx` errors and successful replies alike; a
  stream's `Content-Type` becomes the gateway's `text/event-stream`. A
  provider `X-Should-Retry: false` is forwarded unchanged, and no other
  provider value is passed through. A dispatch that was definitely not
  sent carries `X-Should-Retry: true`; an unknown outcome after dispatch,
  or a failure reading a body the provider has already answered, carries
  `X-Should-Retry: false`.
- Client confirmation: real `codex exec` against the gateway with a mock
  upstream, translated route; live paid-upstream runs and the native route
  are not covered by that evidence (see the matrix).

## Check

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H "Authorization: Bearer $YABANIN_API_KEY" \
  https://gateway.example.internal/v1/models
```

`200` means the gateway accepted the key. It does not start Codex.
