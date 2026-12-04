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

The route is not separately announced on the response. Fidelity loss is
disclosed per field: anything the translation cannot represent is dropped and
named in the `X-Yabanin-Unsupported` response header — `reasoning.effort`,
unknown top-level fields, unsupported input item types, and the like. A
translated response that dropped nothing is wire-compatible with a native
one. Reasoning items resent in `input` (Codex's encrypted-reasoning resend)
are always stripped on the translated route; a chat-completions upstream
cannot carry them.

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

A streamed response ends with exactly one terminal event from the provider:
`response.completed` or `response.incomplete` (success), or
`response.failed` (failure). The gateway appends nothing after the terminal
and ignores any trailing bytes the provider sends after it.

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
models in the OpenAI-compatible shape (`id`, `object`, `created`,
`owned_by`). The listing does not say which models ride the native route;
that depends on the gateway's provider list and org policy (see above), not
on the model entry.

On the translated route, `prompt_cache_key` (Codex's session UUID) is mapped
to session affinity, so all turns of one session land on the same affinity
key.

## Policy compatibility

Organization policy applies on both routes.

- Before dispatch, masking and deny policies run on the request; a deny
  answers 400 (`request blocked by organization policy`) and nothing
  reaches the provider.
- After the upstream reply, masking replaces the body the client sees; a
  deny answers 400 and the reply is withheld.
- A deny tool policy forces the translated route: the request is served by
  translation, with dropped fields announced, rather than forwarded
  natively.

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
- Native route: non-`2xx` provider replies are forwarded with their status
  and a small pass-through header set (`Content-Type`, `Retry-After`,
  `X-Request-Id`). A dispatch that was definitely not sent carries
  `X-Should-Retry: true`.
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
