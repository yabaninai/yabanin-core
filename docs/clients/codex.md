# Codex

Point Codex at the gateway Responses API. This page is the client contract:
what the gateway supports, what it refuses, and what it discloses. Source
anchors are `path:line` ranges at revision `af1e8e6f`. A bare `:line` range
continues the path of the previous anchor on the same line.

## Verification scope

Three kinds of evidence exist, and they are not interchangeable:

- A mock Codex CLI end-to-end run (`TestResponses_CodexCLI_MockE2E`,
  `pkg/gateway/responses_codex_cli_test.go:135`) drives the gateway from an
  in-test HTTP client shaped like the CLI. It is regression coverage, not a
  statement about the real binary (`pkg/gateway/responses_codex_cli_test.go:19-32`).
- The baseline real-binary smoke test (`TestResponses_CodexCLI_RealE2E`,
  `pkg/gateway/responses_codex_real_test.go:63-175`) runs whichever `codex`
  binary it finds. It is intentionally not version-pinned and skips loudly
  when no binary is installed (`pkg/gateway/responses_codex_real_test.go:38-55`,
  `pkg/gateway/responses_codex_real_test.go:64-70`).
- The tool-loop, unsupported-tool and cancel scenarios are pinned. They run
  only when `codex --version` reports `codexExpectedVersion`, `0.167.0`
  unless `YABANIN_CODEX_EXPECT_VERSION` overrides it, and skip loudly
  otherwise
  (`pkg/gateway/responses_codex_real_test.go:201`,
  `pkg/gateway/responses_codex_real_test.go:207-235`). The suite records
  evidence for 0.166.0 (2026-11-03) and 0.167.0 (2026-11-09)
  (`pkg/gateway/responses_codex_real_test.go:191-197`).

The committed request-body capture is from 0.166.0 only
(`pkg/gateway/testdata/compat/real/manifest.json:47-62`). The linked rows in
the [compatibility matrix](../compatibility.md) and
[SDK versions](sdk-versions.md) still record the 2026-11-03 run on 0.166.0;
they lag the 0.167.0 pin. Which scenarios were re-run on 0.167.0 is recorded
only in the suite comment above; the baseline smoke test keeps no version
record of its own.

Every real-binary run covers the translated route against a local mock
upstream. Native forwarding is verified by gateway-level fixtures only; a
real-binary run on the native route is recorded as unverified. A
paid-upstream live run is not covered by either.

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
helper `auth.command` (`pkg/clientconfig/codex.go:29-51`). The default is
`--key-mode env`; `helper` renders `yb harness key --tool codex` as the
command (`pkg/trcli/client_config.go:31-32`,
`pkg/trcli/client_config.go:73-75`). The rendered output never contains key
material.

## Endpoint and route selection

`POST /v1/responses` (`pkg/gateway/gateway.go:1998`). Before any routing, a
non-empty `previous_response_id` is refused on both routes (see
Statelessness). The gateway then selects between two routes
(`wantResponsesNative`, `pkg/gateway/responses_endpoint.go:82-106`):

- **Native forwarding** is selected only when all of these hold: the
  gateway's native-Responses provider list is non-empty (default `openai`;
  `YABANIN_RESPONSES_NATIVE_PROVIDERS`, `pkg/config/config.go:926-935`); the
  body is a JSON object with a non-empty `model`; that model resolves through
  the registry; the resolved provider is on the list; and the tool-policy
  engine reports no enabled deny policy for the organization.
- **Translated** serves everything else, including organizations with a
  loaded deny tool policy.

Three conditions deserve precision:

- A registry resolution error sends the request to the translated route,
  where admission answers 503 (`pkg/gateway/responses_endpoint.go:92-97`).
- "No deny policy" is what `HasDenyPolicies` reports. When the policy rows
  cannot be loaded it returns false
  (`pkg/toolpolicy/toolpolicy.go:520-533`), so a policy-load error selects
  the native route as if the organization had no deny policy.
  `TestResponsesNative_DenyPolicyUsesTranslation` covers the loaded case
  (`pkg/gateway/responses_native_test.go:97`).
- On the translated route the upstream is the resolved model's provider
  endpoint. A chat-completions provider receives `/v1/chat/completions`; a
  model on another protocol is served through that provider's adapter, for
  example an Anthropic target receives `/v1/messages`
  (`pkg/gateway/rt02_test.go:569-585`).

### Native route: what "forwarded" means

The native route is a protocol passthrough, not a byte-identical one. Before
dispatch the request body can change three times:

1. Admission guard hooks may redact it; a deny answers 400
   (`pkg/gateway/admission.go:195-208`, `pkg/gateway/guard.go:39-51`).
2. The pre-upstream organization policy may mask it; a deny answers 400
   (`pkg/gateway/responses_native.go:50-54`,
   `pkg/gateway/gateway_policy.go:1525-1536`).
3. The `model` member is replaced by the resolved canonical model name, so an
   alias becomes its target, and the body is re-encoded from a JSON map: member
   order and formatting are not the client's
   (`pkg/gateway/paid_route_common.go:90-107`,
   `pkg/upstream/client.go:518-533`).
   `TestRT02_Alias_UniformBehavior_AllEndpoints` expects the upstream to see
   the alias target on `/v1/responses`
   (`pkg/gateway/rt02_test.go:536`, `:549-550`).

The reply:

- JSON, non-200: forwarded with the provider's status, body and the
  pass-through headers (`pkg/gateway/responses_native.go:147-158`).
- JSON, 200: forwarded after the post-upstream policy ran on it. A mask
  replaces the body; a deny answers 400 and withholds the reply; when the
  reply was not denied, a failed terminal-facts commit replaces it with a
  500 `accounting_commit_failed` envelope
  (`pkg/gateway/responses_native.go:106-144`).
- SSE: provider frames are relayed as sent, with `Content-Type` set to
  `text/event-stream` (`pkg/gateway/responses_native.go:176-196`). See
  Streaming terminal states for the cases where the gateway writes a frame of
  its own.

Native JSON and pre-SSE native dispatch share gateway error handling. A
non-200 provider response is buffered on both paths before forwarding; a body
read failure produces a gateway error. The successful JSON body is also
buffered, with a size check (`pkg/gateway/paid_route_common.go:218-252`,
`pkg/gateway/responses_native.go:103-196`). Once SSE headers are committed, a
later upstream-body read or relay error cannot add or change a response
header; a provider pass-through header copied before that commit is separate
(`pkg/gateway/responses_native.go:172-180`, `:540-549`).

No header announces these request changes. A client that needs proof of what
the provider received must observe the provider leg, not the gateway.

### Translated route: disclosed request drops

The Responses request is translated into a chat-completions request
(`ResponsesToChat`, `pkg/apiformat/responses_to_chat.go:14-117`) and served by
the gateway's chat handler (`pkg/gateway/responses_endpoint.go:33-51`). The
reply is recomposed as a Responses response.

On this route, fidelity loss is disclosed per field in the comma-separated
`X-Yabanin-Unsupported` response header (capped at 1024 bytes,
`pkg/gateway/responses_endpoint.go:55-67`). The header is computed only from
the request translation (`pkg/gateway/responses_endpoint.go:38-40`); it says
nothing about the response. It is set only when the translation succeeds: an
attempt the translation refuses (`pkg/gateway/responses_endpoint.go:33-37`)
is answered with the translation's error envelope and carries no
`X-Yabanin-Unsupported` header, even when the translation had already
recorded tokens. Each token appears once, and unknown top-level
keys are visited in map order, so their relative order is not stable
(`pkg/apiformat/responses_to_chat.go:789-799`,
`pkg/apiformat/responses_to_chat.go:146-152`). The header names only these
eight token forms, under exactly these conditions:

| Token | Announced when | Source |
| --- | --- | --- |
| `reasoning` | `reasoning` decodes and `reasoning.effort` is present and not null (any value, including an empty string) | `pkg/apiformat/responses_to_chat.go:757-771` |
| `text.verbosity` | `text` decodes and `text.verbosity` is present and not null | `pkg/apiformat/responses_to_chat.go:714-734` |
| `tool:<type>` | a `tools` entry has a `type` other than `function` or `custom`; an entry with no `type` announces `tool:` | `pkg/apiformat/responses_to_chat.go:613-639` |
| `input:<type>` | an `input` item has a non-empty `type` the translation does not handle (anything other than `message`, `function_call`, `custom_tool_call`, `function_call_output`, `custom_tool_call_output`, `reasoning`, `item_reference`); or a user-shaped content part has a non-empty `type` other than `input_text`, `text`, `input_image`, `input_file`, `input_audio`. A missing or empty part `type` takes the text case and announces nothing | `pkg/apiformat/responses_to_chat.go:284-322`, `:361-383` |
| `input` | `input` is present, not null, and begins with neither `"` nor `[` (a number, a boolean, an object) | `pkg/apiformat/responses_to_chat.go:227-245` |
| `tool_choice` | the value is neither `auto`, `none` nor `required`, nor an object with `type` `function` or `custom` and a non-empty `name`; the request proceeds as `auto` | `pkg/apiformat/responses_to_chat.go:689-712` |
| `tool_output_non_text` | (a) an array tool output contains a part whose decoded `type` is non-empty and none of `input_text`, `output_text`, `text`; the part becomes `[non-text tool output omitted]`; an absent or empty decoded `type` takes the text case. Or (b) a tool output (`function_call_output` or `custom_tool_call_output`) is neither a string nor an array that decodes into objects; the raw JSON text is forwarded as the tool message content, not a placeholder. A missing or null output returns before either token is recorded and announces nothing | `pkg/apiformat/responses_to_chat.go:309-311`, `:531-561`, `:801-806` |
| `<unknown key>` | a top-level key outside the recognised set, named by its own key | `pkg/apiformat/responses_to_chat.go:136-152` |

For the committed 0.166.0 capture the header is exactly
`client_metadata,tool:namespace,tool:web_search`
(`pkg/gateway/compat_real_fixtures_test.go:434-437`).

### Translated route: silent losses

The disclosure covers announced request drops only. The lists below are
losses no header and no error mentions.

**Silent request losses.**

| Lost | Condition | Source |
| --- | --- | --- |
| The whole `input` | `input` is null or absent; the request proceeds on `instructions` alone, or fails with 400 `empty_input` when that yields no message | `pkg/apiformat/responses_to_chat.go:227-234`, `:60-62` |
| An input item | it has neither a `type` nor a `role` | `pkg/apiformat/responses_to_chat.go:292-294`, `:316-320` |
| Item members other than `type`, `role`, `content`, `call_id`, `name`, `arguments`, `input` and `output` (`id` and `status` included) | always | `pkg/apiformat/responses_to_chat.go:285-288`, `:325-327`, `:472-477`, `:521-524` |
| `reasoning` items resent in `input` (Codex's encrypted-reasoning resend) | always skipped; a chat-completions upstream cannot carry them | `pkg/apiformat/responses_to_chat.go:312-313` |
| Non-text parts of `system` and `developer` messages | content is flattened to the `text` of its parts, joined by a newline | `pkg/apiformat/responses_to_chat.go:331-333`, `:446-469` |
| Non-text parts of `assistant` messages | content is flattened to the `text` or `refusal` of its parts, concatenated without a separator | `pkg/apiformat/responses_to_chat.go:334-335`, `:415-444` |
| Message boundaries between system messages | leading system messages are merged into one; a later system message becomes a user message prefixed `[system]` and a newline | `pkg/apiformat/responses_to_chat.go:579-611` |
| A user message's content | when it is neither a string nor an array it becomes an empty string | `pkg/apiformat/responses_to_chat.go:346-353` |
| The parts structure of an all-text user message | the parts are joined with a blank line into one string | `pkg/apiformat/responses_to_chat.go:358-387` |
| An image URL | an `input_image` part whose `image_url` is null, malformed, or absent with no `file_id` key, becomes an image part with an empty URL only when no URL string was decoded. A valid `url` string can survive another malformed member such as `detail`. With a `file_id` key and no `image_url` key the part is refused instead (see the refusal table) | `pkg/apiformat/responses_to_chat.go:367-375`, `:395-413` |
| Tool definition members | a `function` tool carries only `name`, `description`, `parameters`, `strict`; a `custom` tool's grammar is folded into a parameter description and cut at 8192 bytes | `pkg/apiformat/responses_to_chat.go:641-657`, `:659-687` |
| Empty `function_call` arguments | missing, null or empty arguments become `{}` | `pkg/apiformat/responses_to_chat.go:505-518` |
| A tool output | missing or null output becomes an empty tool message; an array of only text parts is joined with a newline; neither is announced | `pkg/apiformat/responses_to_chat.go:531-557` |
| `instructions` as a message | when it is not a non-empty string it adds no system message (it is still echoed into the response) | `pkg/apiformat/responses_to_chat.go:221-226`, `:31-33` |
| `safety_identifier` | used only when `user` is empty or absent; whichever is used is echoed as the response's `user` | `pkg/apiformat/responses_to_chat.go:773-787` |
| `reasoning.summary` | never carried; the chat request has no such member | `pkg/apiformat/responses_to_chat.go:757-771`, `pkg/apiformat/chat_types.go:9-24` |
| An unknown `text.format.type` | only `text`, `json_object` and `json_schema` are translated | `pkg/apiformat/responses_to_chat.go:735-754` |
| `store`, `include`, `truncation`, `service_tier`, `max_tool_calls`, `top_logprobs`, `stream_options` | recognised, never forwarded. The client's `stream_options` member is never read: when the request is streamed, the translated chat request sets its own `stream_options` to `include_usage: true`. `metadata` is echoed into the response but not sent upstream | `pkg/apiformat/responses_to_chat.go:136-144`, `:64-72`, `pkg/apiformat/chat_types.go:9-24` |
| A malformed optional value | `prompt_cache_key`, `stream`, `user` and `reasoning` are treated as absent (a metric is counted, no token); `parallel_tool_calls`, `max_output_tokens`, `temperature`, `top_p` and `text` are treated as absent with no token and no metric | `pkg/apiformat/responses_to_chat.go:49-53`, `:65-68`, `:80-107`, `:729-731`, `:765-767`, `:773-778` |

**Silent response losses.** The translated response is recomposed, so these
differ from the provider's reply on every request, with or without a drop
header.

| Lost or replaced | JSON (non-streaming) | SSE (streaming) |
| --- | --- | --- |
| Choices other than the first | only `choices[0]` is used; zero choices answers 502 (`pkg/apiformat/chat_to_responses.go:30-34`, `pkg/apiformat/responses_stream.go:490-497`) | only `choices[0]`, and only while its `index` is 0 (`pkg/apiformat/responses_stream.go:272-278`) |
| Provider ids | gateway-minted `resp_`/`msg_`/`call_`/`fc_`/`ctc_` ids, except a non-empty tool-call `id`, kept as `call_id` (`pkg/apiformat/chat_to_responses.go:40`, `:80-112`) | gateway-minted `msg_`/`fc_`/`ctc_` item ids; `call_id` is the first non-empty upstream tool-call `id` seen for that call, and a `call_` id is minted only when none arrived; gateway-assigned `sequence_number` (`pkg/apiformat/responses_stream.go:292`, `:311-320`, `:365-396`, `:461-467`) |
| Annotations | always `[]` (`pkg/apiformat/chat_to_responses.go:66-70`) | always `[]` (`pkg/apiformat/responses_stream.go:300-308`) |
| `reasoning_content` | not emitted (`pkg/apiformat/chat_to_responses.go:16`) | the delta is never read (`pkg/apiformat/responses_stream.go:279-287`) |
| Refusal, logprobs and other upstream members | refusal is kept as a `refusal` part; logprobs and unknown members are not read (`pkg/apiformat/chat_types.go:80-104`) | `refusal` and `logprobs` deltas have no field to land in (`pkg/apiformat/chat_types.go:136-149`) |
| A malformed chunk | n/a | skipped (`pkg/apiformat/responses_stream.go:256-260`) |
| The event sequence | n/a | gateway-composed events; tool-call arguments and custom-tool input arrive as one delta each at the end of the stream (`pkg/apiformat/responses_stream.go:376-395`) |
| Upstream silence | n/a | the gateway injects `: keepalive` comments (`pkg/apiformat/responses_stream.go:191-229`) |
| `finish_reason` | `length` becomes `incomplete` with `max_output_tokens`; `content_filter` becomes `incomplete` with `content_filter` (`pkg/apiformat/chat_to_responses.go:46-55`) | only `length` becomes `response.incomplete`; every other value, `content_filter` included, becomes `response.completed` (`pkg/apiformat/responses_stream.go:352-359`) |
| Response fields | fixed or echoed from the request: `previous_response_id` null, `store` false, `truncation` `disabled`, `temperature` and `top_p` default 1.0 and `parallel_tool_calls` default true unless the request set them (`pkg/apiformat/chat_to_responses.go:118-155`) | the same projection (`pkg/apiformat/responses_stream.go:410-459`) |
| Headers set by the chat handler (`X-Cache`, `X-Residency-*`, `X-Yabanin-Model-Fallback`) | not forwarded; only `Content-Type` is set (`pkg/apiformat/responses_stream.go:486-504`) | `X-Yabanin-*`, `X-Cache*` and `X-Residency-*` are forwarded (`pkg/apiformat/responses_stream.go:173-180`) |

Separately from translation, the organization's tool policy can strip denied
`tool_calls` from a reply (JSON at `pkg/gateway/chat.go:1463`, SSE at
`pkg/gateway/stream.go:826-833`), and a masking policy can replace content.
Neither is part of `X-Yabanin-Unsupported`.

An empty `X-Yabanin-Unsupported` header therefore does not establish wire
equivalence with a native response. It means only that the request
translation announced nothing.

## Translated-route refusals

The translation refuses, with 400 and an `invalid_request_error` envelope,
what it cannot carry (`rejectUnsupported`,
`pkg/apiformat/responses_to_chat.go:183-200`). Two definitions apply
throughout.

- **Empty is literal.** The raw JSON value, trimmed, equals `null`, `""`,
  `{}` or `[]` (`emptyJSON`, `pkg/apiformat/responses_to_chat.go:202-205`). A
  container with inner whitespace such as `{ }` is not empty.
- **A key is checked only when present.** An absent key is never checked.

Top-level fields, on the translated route:

| Field | Refused when | Code | Source |
| --- | --- | --- | --- |
| `conversation` | present and not empty | `conversation_not_supported` | `pkg/apiformat/responses_to_chat.go:187-189` |
| `background` | present and decodes to `true` | `background_not_supported` | `pkg/apiformat/responses_to_chat.go:190-195` |
| `prompt` | present and not empty | `prompt_templates_not_supported` | `pkg/apiformat/responses_to_chat.go:196-198` |

`previous_response_id` is different: it is refused on both routes, before
route selection (see Statelessness).

Media and reference refusals are bounded by role:

| Refusal | Applies to | Exact condition | Source |
| --- | --- | --- | --- |
| `item_reference_not_supported` | an `input` item of any role | the item's `type` is `item_reference` | `pkg/apiformat/responses_to_chat.go:314-315` |
| `input_file_not_supported`, `input_audio_not_supported` | only a content part of a **user-shaped** message item | part `type` is `input_file` or `input_audio` | `pkg/apiformat/responses_to_chat.go:361-379` |
| `input_image_file_id_not_supported` | only a content part of a **user-shaped** message item | part `type` is `input_image`, a `file_id` **key** is present and no `image_url` **key** is present | `pkg/apiformat/responses_to_chat.go:367-373` |

A **user-shaped** message item is `type: "message"` whose `role` is not
`system`, `developer` or `assistant`. It covers `user`, an unknown role, a
role with no `type`, and no role at all
(`pkg/apiformat/responses_to_chat.go:292-297`,
`pkg/apiformat/responses_to_chat.go:324-343`).

Not refused, and not announced:

- `system`, `developer` and `assistant` message items never reach the media
  check. Their content is flattened to text, so a file, audio or image part
  there is dropped silently (`pkg/apiformat/responses_to_chat.go:331-335`,
  `pkg/apiformat/responses_to_chat.go:415-469`).
- The check is on key presence, not value. An `input_image` part with
  `file_id` and `"image_url": null` is not refused; it is forwarded as an
  image part with an empty URL (`pkg/apiformat/responses_to_chat.go:367-375`,
  `pkg/apiformat/responses_to_chat.go:395-413`).

The native route does not run the translated checks; it forwards the same
fields subject to the request changes described above.

## Statelessness

The gateway keeps no response state on any path.

- `previous_response_id` is refused with 400
  (`previous_response_not_supported`) on both routes, for any non-empty value
  and any shape, before any upstream call
  (`pkg/apiformat/responses_to_chat.go:173-181`,
  `pkg/gateway/responses_endpoint.go:25-28`). Codex's full-history resend
  (`store=false`) is the supported flow. Send the whole conversation in
  `input` every turn.
- Requests are served synchronously. There is no route to retrieve or cancel
  a response after the fact (`GET /v1/responses/{id}` and
  `POST /v1/responses/{id}/cancel` do not exist on the gateway). Do not set
  `background: true`: the translated route refuses it with 400
  (`background_not_supported`); the native route forwards the field and
  leaves it to the provider.

## Streaming terminal states

A streamed response that reaches a connected client normally ends with
exactly one terminal event — `response.completed` or `response.incomplete`
on success, `response.failed` on failure. This is not unconditional: a
native stream that ends cleanly with no terminal accepted by the relay after
tail recovery carries none when its facts commit, and a client that disconnects
can miss the frame. A terminal accepted by the relay may still be held until
admitted invocation facts commit, then released to the client. How the terminal
is produced differs by route. Relay acceptance, client delivery and the
handler's selected outcome are separate facts; none alone proves consumer
delivery or billing.

**Reading the handler-outcome columns.** Each **Handler outcome** cell names
the finisher selected and the termination passed to it; it is not a claim that
an event was published, delivered to the consumer, or charged. For an admitted
invocation, terminal facts commit before the asynchronous publication attempt
(`pkg/gateway/invocation.go:313-365,464-484,521-531`). A facts-commit failure
withholds that attempt (`pkg/gateway/events.go:540-547`). Legacy or
non-admitted paths need not have invocation facts. Publication is asynchronous:
an attempt does not prove consumer delivery or a debit. The reservation gate
stamps a valid termination only when a reservation exists; reservations mode
`off` makes no reservation (`pkg/gateway/reservation_gate.go:57-59,
233-236,254-263`).

**Native route.** Tail recovery parses a recoverable final frame first. The
handler then checks for a drain error with a live context and no accepted
terminal, checks for an accepted `response.failed`, and otherwise selects
completion; an accepted terminal stops further reads
(`pkg/gateway/responses_native.go:209-216,364-381,410-445,449-463,475-500`). A successful
provider terminal may be held until admitted invocation facts commit; an
already delivered `response.failed` is not followed by another terminal if
that commit fails (`pkg/gateway/messages_native.go:256-270,302-317,329-354`,
`pkg/gateway/responses_native.go:209-233,267-277`).

| Ending | The client gets | Handler outcome | Source |
| --- | --- | --- | --- |
| Provider terminal accepted by relay, then stream ends | the provider terminal if delivered; an admitted success terminal can be held and replaced by `accounting_commit_failed` if facts fail | selects `request.completed`, or `request.failed` for a provider `response.failed`; publication is conditional | `pkg/gateway/responses_native.go:209-233,267-277,427-441`; `pkg/gateway/messages_native.go:256-270,302-317,329-354` |
| Clean EOF with no terminal accepted by the relay after tail recovery | no terminal on the ordinary completion path; if admitted invocation facts fail, one appended `response.failed`, code `accounting_commit_failed`. A salvaged complete terminal accepted into the admitted hold is released after facts commit | selects `request.completed`; fact commit and any publication attempt are conditional | `pkg/gateway/responses_native.go:209-233`, `pkg/gateway/responses_native.go:453-458` |
| Client disconnect with no terminal accepted after tail recovery | nothing is guaranteed; writes stop at the first failure and only buffered bytes are drained | if the request context is cancelled, selects `request.completed`, termination `client_cancel`, with usage read so far; an accepted provider `response.failed` instead selects failure | `pkg/gateway/responses_native.go:209-216,364-381,410-416`, `pkg/gateway/completions_endpoint.go:454-459` |
| Read failure or idle timeout with no terminal accepted and request context still live | one appended `response.failed`, code `server_error` (best-effort); a torn partial line is withheld, a complete final event missing its separator is closed and forwarded | selects `request.failed`; termination is `idle_timeout` if the watchdog fired, otherwise `upstream_error` | `pkg/gateway/responses_native.go:209-216,242-261,282-284,447-463` |
| Transport error after a terminal was accepted by the relay | a later transport error does not replace that terminal; if it was `response.failed`, a facts-commit failure adds no second frame. A successful provider terminal held on the admitted durable-store path is replaced, not followed, if facts fail | follows the accepted terminal; publication remains conditional | `pkg/gateway/responses_native.go:209-216`, `:217-233`, `:267-277`; `pkg/gateway/messages_native.go:261-270`, `:302-317`, `:329-354` |
| Terminal-facts commit fails after a provider success terminal | the held success terminal is dropped and one `response.failed`, code `accounting_commit_failed`, closes the stream | selects `request.completed`; facts failure withholds the publish call | `pkg/gateway/responses_native.go:217-231`, `pkg/gateway/messages_native.go:329-349`, `pkg/gateway/events.go:540-547` |

**Translated route, JSON.** After a successful chat handler result, the
handler selects the `request.completed` finisher before converting
`choices[0]` into a Responses body
(`pkg/gateway/chat.go:1532-1546`,
`pkg/apiformat/chat_to_responses.go:15-157`,
`pkg/apiformat/responses_stream.go:486-504`). Conversion is not a new
finisher decision. When admitted terminal facts cannot be committed, the client gets a 500
`accounting_commit_failed` envelope instead of the body
(`pkg/gateway/chat.go:1532-1546`).

An upstream failure whose outcome is unknown — for example the provider
answered 200 and the reply body could not be read
(`pkg/upstream/client.go:341-344`) — is wrapped in a terminal policy carrier
by `chatRetryError` (`pkg/gateway/chat.go:985-1027`,
`pkg/gateway/chat.go:759-768`). It is therefore neither retried on the same
model (`pkg/gateway/chat.go:785-796`) nor failed over to the next one
(`pkg/gateway/chat.go:963-966`, `pkg/router/fallback.go:300-307`). The client
gets 502 with type `api_error`, the message
`upstream outcome unknown; request was not retried`, and no `code` member
(`pkg/gateway/chat.go:1106-1116`; an empty code is omitted,
`pkg/apierrors/openai.go:35-38`). On `/v1/responses` that envelope is
re-rendered with `"code": null`
(`pkg/apiformat/responses_stream.go:506-547`). `upstream_outcome_unknown` is
the carrier's internal code (`pkg/gateway/chat.go:764`); it is not written on
this path. No analytics event is published: the reservation is settled locally
with zero spend and no termination is stamped (`pkg/gateway/chat.go:1109`,
`pkg/gateway/reservation_gate.go:282-287`). The fixture
`TestN03P6T08_UnknownOutcome_NeverRetriedNeverBilled` pins the 502, the
message, exactly one upstream call and an empty event capture, on the chat
endpoint (`pkg/gateway/n03p6t08_recovery_retry_test.go:288-308`). No
`X-Should-Retry` header is set on this path (read from source; the fixture
does not check the header). Any other upstream failure — one that
`rejectChatAttempt` does not end as a refusal — selects the
`request.failed` finisher with termination `upstream_error` and no usage
(`pkg/gateway/chat.go:842-898`). Publication and termination stamping follow
the conditions above (`pkg/gateway/events.go:540-547`); stamping requires a reservation
(`pkg/gateway/reservation_gate.go:254-263`).

**Translated route, SSE.** The gateway composes every event itself from the
chat-completions stream (`ResponsesStreamWriter`,
`pkg/apiformat/responses_stream.go:244-363`). `response.created` and
`response.in_progress` open the stream when the first frame is written
(`pkg/apiformat/responses_stream.go:158-189`). The chat `[DONE]` terminator
becomes the terminal: finish reason `length` gives `response.incomplete`
with `max_output_tokens`, any other reason gives `response.completed`
(`pkg/apiformat/responses_stream.go:329-363`). An in-band upstream error
chunk becomes `response.failed` whose `error.code` is the upstream error's
`code`, else its `type`, else `server_error`
(`pkg/apiformat/responses_stream.go:261-265`,
`pkg/apiformat/responses_stream.go:398-405`,
`pkg/apiformat/responses_stream.go:549-569`). A chunk carrying only
`{"error":{"type":"overloaded_error"}}` therefore surfaces as
`response.failed` with `error.code` `overloaded_error`, and one whose `error`
member does not decode as an object surfaces with `server_error`.

The chat handler holds `[DONE]` back until its terminal facts commit, but
only for an admitted request with a live durable store
(`pkg/gateway/stream.go:1153-1160`, `pkg/gateway/stream.go:1663-1672`). When
the terminator is not held, the terminal reaches the client as soon as
`[DONE]` does, before the commit.

| Ending | The client gets | Handler outcome | Source |
| --- | --- | --- | --- |
| Chat `[DONE]` with a finish reason | Ordinarily `response.completed` or `response.incomplete`; if held for an admitted request, it is emitted only after finalization. If not held, it can reach the client before finalization | selects `request.completed`; facts commit and publication are conditional | `pkg/apiformat/responses_stream.go:252-255`, `:329-363`, `pkg/gateway/stream.go:1153-1160,1663-1672` |
| Upstream EOF without its terminal, OpenAI-style handler (returns error, writes no `[DONE]`) | Ordinarily `response.failed`, `api_error`, "stream interrupted", only if no prefix abort or earlier in-band failure terminal already ended the Responses writer | ordinarily selects `request.failed`, termination `upstream_error`; publication/stamping conditional as above | `pkg/provider/stream.go:79-99`, `:148-167`, `:314-335`; `pkg/gateway/stream.go:315-328`, `:1553-1572`, `:1630-1638`; `pkg/gateway/stream_policy.go:264-293`, `:356-386` |
| Upstream EOF without its terminal, Anthropic or Bedrock handler (writes `[DONE]` and returns error) | Ordinarily, absent prefix abort or an earlier terminal: if `[DONE]` is held, it is dropped and `response.failed`, `api_error`, "stream interrupted" is written; if not held, it can become `response.completed` or `response.incomplete` and no later failure frame replaces it | ordinarily selects `request.failed`, termination `upstream_error`; publication/stamping conditional as above | `pkg/provider/stream.go:595-604`, `pkg/provider/bedrock_stream.go:100-110`, `pkg/gateway/stream.go:1158-1160,1561-1570,2039-2050`; `pkg/gateway/stream_policy.go:264-293`, `:356-386` |
| Upstream EOF without a `finishReason`, Vertex handler (writes `[DONE]`, reports success) | Absent prefix abort, ordinary success is `response.completed`; if held, failed finalization replaces it with `response.failed`, code `accounting_commit_failed` | ordinarily selects `request.completed`; prefix abort can preempt it, and publication/stamping remain conditional | `pkg/provider/vertex_stream.go:75-84`, `pkg/apiformat/responses_stream.go:352-359`, `pkg/gateway/stream.go:315-328,1158-1165,1657-1672`, `pkg/gateway/stream_policy.go:264-293,356-386` |
| Read failure before a terminal, watchdog not fired and context live | Ordinarily `response.failed`, `api_error`, "stream interrupted", unless a prefix abort or earlier in-band failure terminal has already ended the Responses writer | ordinarily selects `request.failed`, termination `upstream_error`; publication/stamping conditional as above | `pkg/gateway/stream.go:1553-1572,1630-1638`; `pkg/apiformat/responses_stream.go:235-265,398-407`; `pkg/gateway/stream_policy.go:264-293,356-386` |
| Drain failure with idle watchdog fired | Ordinarily `response.failed`, `api_error`, "upstream stream idle timeout" | selects `request.failed`, termination `idle_timeout`, even if the context is also cancelled; publication/stamp remain conditional | `pkg/gateway/stream.go:1553-1571,1630-1638` |
| Drain failure with watchdog not fired and context cancelled | No final frame is guaranteed; an error frame is best-effort | selects `request.failed`, termination `client_cancel`; publication/stamp remain conditional | `pkg/gateway/stream.go:2161-2177,1630-1638`, `pkg/gateway/responses_cancel_test.go:180-185` |
| Read failure after `[DONE]` reached the client | No second frame replaces the delivered terminal | selects `request.failed` ("stream drain failed: …"); publication/stamp remain conditional | `pkg/gateway/stream.go:1563-1570,1630-1638`, `pkg/gateway/n03p1t06_joint_scenario_test.go:595-631` |
| Read failure while `[DONE]` is held | The held terminator is dropped and `response.failed`, `api_error`, is written, unless an earlier terminal or prefix abort already ended the response | selects `request.failed`; publication/stamp remain conditional | `pkg/gateway/stream.go:1561-1570`, `pkg/gateway/stream_policy.go:264-293,356-386` |
| Facts commit fails after a clean drain | If held, the terminator is dropped and `response.failed`, code `accounting_commit_failed`, is written. If not held, the completion was already emitted and is not replaced | selects `request.completed`; facts failure withholds the publish call | `pkg/gateway/stream.go:1640-1671`, `pkg/gateway/events.go:540-547`, `pkg/apiformat/responses_stream.go:244-247,261-265` |
| Prefix policy deny | If the abort is emitted, `response.failed`, code `policy_aborted`, ends the stream before ordinary EOF/finalization handling | selects `request.failed`, termination `policy_denied`; publication and termination stamp are conditional | `pkg/gateway/stream_policy.go:264-293`, `pkg/gateway/stream.go:1038-1116`, `pkg/gateway/events.go:523-547`, `pkg/gateway/reservation_gate.go:254-263` |
| Connection-phase refusal that wrote a non-200 status first: request never sent, unsupported feature, unknown outcome, or a policy denial whose status is at least 400 | no Responses event. The chat handler's SSE error frame leaves as written: a non-200 response with `Content-Type: application/json` whose body is `data: {"error":…}` then `data: [DONE]` | no analytics finisher/publication; any reservation is handled locally | `pkg/gateway/stream.go:621-680`, `pkg/apiformat/responses_stream.go:85-95,506-547` |
| Generic connection-phase exhaustion: every fallback attempt failed, the last error is none of the four typed refusals in the row above, and not every candidate's circuit is open | 200 `text/event-stream`: `response.created`, `response.in_progress`, then one `response.failed` carrying the chat error frame's `type` as `code` | selects `request.failed`, termination `upstream_error`, no usage; publication and stamp remain conditional | `pkg/gateway/stream.go:685-756,531-536`; `pkg/apiformat/responses_stream.go:103-121,261-265` |
| Breaker refusal, at admission or at connection phase when every candidate's circuit is open | the same 200 `text/event-stream` shape with one `response.failed`, code `service_unavailable_error` | no analytics finisher/publication; any reservation is handled locally | `pkg/gateway/stream.go:579-585,682-692,531-536`; `pkg/apiformat/responses_stream.go:103-121,261-265` |

The connection-phase and upstream-EOF rows are source traces: the fixtures
reviewed for this page do not assert those shapes on `/v1/responses`. The unknown-outcome branch of the first
connection-phase row (`pkg/gateway/stream.go:657-665`) is the streaming twin
of the JSON paragraph above.

Two consequences follow. A disconnected client need not receive any final
frame on either route (`pkg/gateway/responses_cancel_test.go:104-106,
186-188`). On the translated route an ordinary, unheld `[DONE]` can reach the
client before finalization; later failure does not replace that terminal. A
terminal on the wire is not evidence that admitted facts committed, that an
asynchronous publication reached the consumer, or that a debit occurred.

## Cancellation and billing

A client hangup (SIGINT) exits the CLI; in the traced pre-terminal cancel
paths the gateway tears down the upstream relay and selects the route-specific
finisher described below. Whether that finisher's
event publication and stamping follow the conditions under
Reading the handler-outcome columns. The real-binary cancel scenario is pinned to
0.167.0 on the translated route
(`pkg/gateway/responses_codex_real_test.go:760-919`); the native-route
finisher is covered by gateway fixtures only.

| | Native stream | Translated stream |
| --- | --- | --- |
| Handler outcome in the traced pre-terminal cancel path | selects `request.completed` unless a provider `response.failed` terminal was accepted, which selects `request.failed` | selects `request.failed` when the translated cancel ends in the traced drain-error path |
| Termination passed in that path | `client_cancel` when the live request context is cancelled | drain classification checks watchdog fired first (`idle_timeout`), then cancelled context (`client_cancel`), otherwise `upstream_error`; this is precedence, not event chronology |
| Usage | the usage read off the relayed frames | the usage read before the cut |
| Asserted by the fixture | event type, endpoint `responses`, 7 input and 0 output tokens, the classifier's return value and the cut wire | event type, endpoint `responses`, the classifier's return value and the cut wire; usage is not asserted |
| Fixture | `pkg/gateway/responses_cancel_test.go:87-106` | `pkg/gateway/responses_cancel_test.go:173-188` |
| Finisher code | `pkg/gateway/responses_native.go:558-576`, `pkg/gateway/completions_endpoint.go:454-459` | `pkg/gateway/stream.go:1527-1551`, `:1630-1638` |

This table describes a native pre-terminal cancel that reaches the completion
finisher and a translated cancel that ends in a drain error; it does not
generalize to every client hangup. An earlier terminal, prefix abort, or idle
timeout can select another branch before client-cancel handling. The translated real-binary fixture holds
the upstream open to avoid racing its own end
(`pkg/gateway/responses_codex_real_test.go:760-770`, `:846-876`, `:883-917`).
The fixtures do not establish a durable settlement or a bill. Neither reads
`ev.Termination` or `ev.Reservations`: each checks the event type and calls
a context classifier directly, and on the translated route that classifier,
`completionTermination`, is not the function the finisher consults
(`drainFailureTermination`, `pkg/gateway/stream.go:1630-1638`). No fixture
reviewed asserts what the consumer charges for either cancel.

**Billing depends on the event actually consumed.** The consumer dispatches
by event class (`services/loggerd/consumer/stream.go:719-721`). The following
rules describe only a delivered `request.failed` event handled by
`handleRequestFailedProfile`, which reads its termination and usage
(`services/loggerd/consumer/stream.go:862-921`); the cancel fixtures do not
execute that consumer. A gateway publication attempt alone does not prove
delivery. The rules also describe intents, not completed debits:

- A failed request whose termination is `upstream_error` and whose usage is
  known is absorbed by the platform: no charge intent in any mode
  (`services/loggerd/consumer/stream.go:887-899`,
  `services/loggerd/consumer/stream.go:917-921`).
- A failed request with known usage and a positive quote under any other
  termination, `client_cancel` and `idle_timeout` included, creates charge
  intents when the organization's reservations mode is `enforce`; `shadow`
  only counts what would be billed; `off` bills nothing
  (`services/loggerd/consumer/stream.go:932-960`). The intents are
  `settlement_jobs` intent rows, one per charged scope, committed with the request
  log row (`services/loggerd/consumer/stream.go:81-92`,
  `services/loggerd/consumer/stream.go:1007-1023`,
  `services/loggerd/consumer/stream.go:1043-1091`).
- A traced native pre-terminal cancel selects the `request.completed`
  finisher with its observed usage (`pkg/gateway/responses_native.go:558-576`).
  Its consumer billing result is not established by the cited cancel fixture
  or by the `request.failed` rules above.

Thus, if the consumer receives a `request.failed` event with known, positively
priced partial usage and a non-`upstream_error` termination, the failed-handler
rules allow charge intents in enforce mode. This includes the traced translated
cancel classification when its event is delivered; a native idle timeout is
covered only to the extent it selects and publishes that same event class.
Only a durable consumer/ledger observation establishes what was charged; an
intent or publication attempt is not a debit.

## Model discovery

`GET /v1/models` and `GET /v1/models/{id}` list the registry's enabled
models and model aliases in the OpenAI-compatible shape (`id`, `object`,
`created`, `owned_by`) (`pkg/gateway/models_endpoint.go:62-118`,
`pkg/gateway/models_endpoint.go:258-285`).

- **Source.** With a database the list is the enabled `models_registry` rows
  plus `model_aliases`, cached for 30 seconds (`pkg/gateway/models_endpoint.go:60`,
  `pkg/gateway/models_endpoint.go:120-147`). Without one, the list is the
  configured fallback model alone, or empty when none is configured
  (`pkg/gateway/models_endpoint.go:149-161`).
- **Filtering.** The list is already filtered for the calling key: a
  key-scoped whitelist entry decides first and a team-scoped entry second,
  and a model with neither entry is allowed
  (`pkg/whitelist/loader.go:37-72`). An alias is checked on its target
  (`pkg/gateway/models_endpoint.go:217-221`). A request with no key identity
  is allowed everything (`pkg/whitelist/loader.go:45-48`).
- **List versus detail.** The list is capped at `?limit=` entries (default and
  maximum 1000; an invalid value falls back to 1000)
  (`pkg/gateway/models_endpoint.go:235-245`). The OpenAI list shape has no
  `has_more`, so a truncated list is not marked
  (`pkg/gateway/models_endpoint.go:265-268`). `GET /v1/models/{id}` is not
  capped: it answers 200 for an id in the filtered list and 404
  (`model not found`) otherwise (`pkg/gateway/models_endpoint.go:180-197`).
- **503.** Both endpoints answer 503 `models_unavailable` when no lister is
  configured or the registry lookup fails (2-second bound), and 503
  `whitelist_check_unavailable` when a whitelist lookup fails
  (`pkg/gateway/models_endpoint.go:199-233`).

The listing does not say which models ride the native route; that depends on
the gateway's provider list and org policy (see above), not on the model
entry.

### Session affinity

On the translated route, `prompt_cache_key` (Codex's session UUID) becomes
the request's session id (`X-Session-Id`), so all turns of one session share
one session identity. This applies only when the request carries no
non-empty `X-Session-Id` header — a non-empty header wins — and the value is
a well-formed id: 1 to 128 characters drawn from letters, digits, `.`, `_`,
`:` and `-`, the shape `X-Yabanin-Task` accepts
(`pkg/gateway/responses_endpoint.go:46-48`, `pkg/budget/task.go:10-19`).
Otherwise the field is ignored for affinity and is not announced.

Session identity is a routing and attribution input, not a same-backend
guarantee: the chat handler consumes it as the request's session id, for
example as the preferred-model hint of tier routing
(`pkg/gateway/admission.go:181`, `pkg/gateway/chat.go:507-514`).

## Policy compatibility

Organization policy attaches by endpoint: `responses` on the native route,
`chat` on the translated route, which rides the chat-completions relay. Which
stages run depends on the route, the policy runtime mode, and on the
translated route whether the answer came from the cache.

**Route selection.** A loaded deny tool policy forces the translated route
(`pkg/gateway/responses_endpoint.go:101-104`).

**Runtime mode.** With the runtime off or absent, or no organization
resolved, no policy runs (`pkg/gateway/gateway_policy.go:1495-1500`). In
shadow mode every policy is compiled as shadow, so it never mutates and never
denies (`pkg/gateway/gateway_policy.go:738-743`). Everything below describes
enforce mode.

**Pre-dispatch, both routes, JSON and stream.** Masking and deny policies run
on the request; a deny answers 400 (`request blocked by organization policy`,
code `content_policy_violation`) and nothing reaches the provider
(`pkg/gateway/gateway_policy.go:1518-1536`; native call site
`pkg/gateway/responses_native.go:50-54`). A mask rewrites the forwarded body
on the native route too.

**Post-upstream, non-streaming, both routes.** Masking replaces the body the
client sees; a deny answers 400 (`response blocked by organization policy`,
code `content_policy_violation`) and the reply is withheld
(`pkg/gateway/responses_native.go:114-128`, `pkg/gateway/chat.go:1584-1597`).
If the denied request's terminal facts cannot be committed, the routes
diverge. On the translated route the 400 is replaced by the 500
`accounting_commit_failed` envelope (`pkg/gateway/chat.go:1880-1886`); the
native route keeps the 400 and only logs the withheld event
(`pkg/gateway/responses_native.go:119-125`).

**Post-upstream, live translated stream.** The stream stages run only when a
`stream_prefix` or `stream_final` policy is attached to `chat` for the
organization (`pkg/gateway/stream.go:973-1020`).

- A prefix deny selects the in-band `response.failed` frame, code
  `policy_aborted`. If emitted, the abort travels inside the 200 SSE response (the
  Responses stream opens with `response.created` when the first frame is
  written), so it is not an HTTP 400. The handler selects the `request.failed`
  finisher and `policy_denied` termination, but can withhold publication and
  may not stamp termination when no reservation exists (`pkg/gateway/stream_policy.go:264-293`,
  `pkg/pipeline/streaming/prefixgate.go:230-239`, `pkg/gateway/stream.go:1038-1116`,
  `pkg/gateway/events.go:523-547`, `pkg/gateway/reservation_gate.go:254-263`).
- A final-stage deny arrives after delivery and cannot recall bytes: it is
  degraded to a flag on the decision record and the stream is not cut
  (`pkg/gateway/stream_policy.go:103-119`,
  `pkg/gateway/stream_policy.go:400-411`).

**Post-upstream, native stream.** No post-upstream policy runs
(`pkg/gateway/responses_native.go:160-234`). Output masking and output denial
are not applied on this path; only the pre-dispatch check covers it. This is
a current limit.

**Cached translated replies.** A warm cache entry is re-governed with the
current policy before anything is written (`pkg/gateway/chat.go:1153-1184`):
when no earlier post-upstream denial returns and execution reaches the active
replay checker with policy runtime and organization available, the checker
runs on the cached document. For a streaming request the `stream_final` stage runs while the
`stream_prefix` stage runs only when the cached document has content text
(`pkg/gateway/chat.go:1247-1275`,
`pkg/gateway/gateway_policy.go:1593-1645`). A deny at either stage answers
HTTP 400 (`response blocked by organization policy`,
`content_policy_violation`) before any SSE byte. A final-stage deny is
terminal here, unlike a live stream, because nothing has been issued
(`pkg/gateway/chat.go:1365-1411`). Cache replays require a cache service and,
for streams, `cache_stream_enabled` (`pkg/gateway/chat.go:1225-1233`).

Tool-call gating is separate from the adapter's request-field disclosure: see
Silent losses.

## Bring your own provider key (BYOK)

Your org admin adds the upstream provider key once in the admin console
(**Settings → Provider keys** — see [BYOK](../byok.md)). When the model routes
through the org credential, the client needs no changes: keep the
`yb_…` gateway key above and the gateway authenticates upstream with the org
key.

## Limits

- Auth surface: bearer credentials only, read from `Authorization` (or from
  `x-api-key` when `Authorization` is absent, `pkg/gateway/auth.go:71-78`).
  `yb_…` is one example, not the only accepted credential: among others, the
  configured static gateway key (`pkg/gateway/auth.go:105-131`) and a
  resolved `ybs_…` session key (`pkg/auth/resolver.go:286-292`) are accepted
  as well. The Codex ChatGPT-OAuth login (`codex login`) is not supported;
  configure `env_key` or the helper as shown above.
- Wire behavior of the tested turns: the committed 0.166.0 capture sends
  `store=false` and carries no `previous_response_id` member at all
  (`pkg/gateway/testdata/compat/real/codex_responses_turn.json:490-509`);
  the 0.167.0-pinned assertion accepts `previous_response_id` as null or
  absent (`pkg/gateway/responses_codex_real_test.go:372-389`). So the tested
  turns never carried a continuation id. The pinned tool-loop scenario asserts
  that its second turn carries at least three input items and items of both
  tool types, `function_call` and `function_call_output`; it does not check
  the identity or content of the user turn
  (`pkg/gateway/responses_codex_real_test.go:582-601`); the 0.166.0
  capture is a single turn and shows no resend by itself.
  Whether 0.167.0 emits the member as null or omits it is undetermined: no
  0.167.0 body capture is committed, and a version-bound capture would settle
  it. The suite records that 0.166.0 has no config lever to force
  `previous_response_id` on a custom provider
  (`pkg/gateway/responses_codex_real_test.go:191-197`); the 0.167.0 config
  behavior is undetermined until a version-bound config and source check with
  a capture.
- An unsupported tool call the CLI cannot register is fed back verbatim as
  `unsupported call: <name>`, and the run completes with the limitation
  reported (`pkg/gateway/responses_codex_real_test.go:682-694`,
  `pkg/gateway/responses_codex_real_test.go:745-749`).
- Native route: provider replies are forwarded with their status and a
  small pass-through header set (`Content-Type`, `Retry-After`,
  `X-Request-Id`), and a provider `X-Should-Retry: false` is forwarded
  unchanged; no other provider header is passed through
  (`pkg/gateway/responses_native.go:540-549`). On JSON and before SSE is
  committed, a dispatch error carries `X-Should-Retry: true` if definitely
  not sent, otherwise `false`. A buffered-body read or size failure also
  carries `false`; non-200 responses are buffered on both paths (their buffer
  is capped). Once SSE headers are committed, a later error cannot change the
  retry header (`pkg/gateway/paid_route_common.go:218-252`,
  `pkg/gateway/responses_native.go:91-106,147-180`).
- Client confirmation: real `codex exec` against the gateway with a mock
  upstream, translated route; live paid-upstream runs and the native route
  are not covered by that evidence (see the matrix).

## Residuals and follow-up proposals

This section binds what exists to symbols and records the residual. Each
residual marked *proposal below* has one proposal with its success example,
two failure cases and an independent oracle. **Undetermined** means the
source cannot settle the point; the evidence that would is named with it.

| Area | What exists | Residual |
| --- | --- | --- |
| Route selection | `wantResponsesNative` (`pkg/gateway/responses_endpoint.go:82-106`) | A tool-policy load error selects the native route (`pkg/toolpolicy/toolpolicy.go:523-527`). Whether that should fail closed is an owner decision; no proposal below. |
| Native request | `responsesNative` (`pkg/gateway/responses_native.go:24-84`), `paidUpstreamClient` (`pkg/gateway/paid_route_common.go:90-107`), `upstream.OverrideModelRaw` (`pkg/upstream/client.go:518-533`) | The three request changes are unannounced. Disclosing them is an owner decision; no proposal below. |
| Request translation | `ResponsesToChat` (`pkg/apiformat/responses_to_chat.go:14-117`), `addDropped` (ten call sites, eight token forms, `pkg/apiformat/responses_to_chat.go:789-799`) | The silent request losses above, bound to `translateInputItem`, `translateMessageItem`, `userContent`, `textOf`, `assistantText`, `toolOutputText`, `applyTextFormat`, `applyUser`, `normalizeSystems` (`pkg/apiformat/responses_to_chat.go:284-343`, `:345-393`, `:415-469`, `:531-561`, `:579-611`, `:714-787`). Which are acceptable for a full-fidelity claim is an owner decision; no proposal below. |
| Response recomposition | `ChatToResponses` (`pkg/apiformat/chat_to_responses.go:15-157`), `ResponsesStreamWriter` (`pkg/apiformat/responses_stream.go:244-363`) | `content_filter` maps to `incomplete` in JSON and to `completed` in SSE (`pkg/apiformat/chat_to_responses.go:46-55`, `pkg/apiformat/responses_stream.go:352-359`). Which is intended is undetermined; the Responses stream contract for `content_filter` would settle it. No proposal below. |
| Translated JSON headers | `finishJSONLocked` (`pkg/apiformat/responses_stream.go:486-504`) | Headers the chat handler sets (`X-Yabanin-Model-Fallback`, `X-Residency-*`, `X-Cache`) are not forwarded on the JSON path, while the SSE path forwards them (`pkg/apiformat/responses_stream.go:173-180`). Read from source; no fixture was found that asserts it on this path. No proposal below; an owner decision. |
| Native stream terminal | `responsesNativeStream` (`pkg/gateway/responses_native.go:160-234`), `relayResponsesSSE` (`pkg/gateway/responses_native.go:475-483`) | On clean EOF with no terminal accepted by the relay after tail recovery, no terminal is appended when facts commit; `accounting_commit_failed` is appended if completion facts fail. A salvaged complete terminal accepted into the admitted hold is released after facts commit. Proposal below. |
| Disconnect and settlement | `finishDrainFailure` (`pkg/gateway/stream.go:1527-1551`), `drainFailureTermination` (`pkg/gateway/stream.go:1630-1638`), `finishResponsesNative` (`pkg/gateway/responses_native.go:558-623`), consumer `handleRequestFailedProfile` (`services/loggerd/consumer/stream.go:862-910`) | Route-dependent finisher and mode-dependent charge. Proposal below. |
| Policy on the native stream | `responsesNativeStream` (`pkg/gateway/responses_native.go:160-234`) | No post-upstream masking or denial. Whether native streams should carry it, and how without buffering the whole reply, is undetermined; an owner decision. No proposal below takes it up. |
| Real-binary acceptance | `requirePinnedCodex` (`pkg/gateway/responses_codex_real_test.go:207-235`) | Native route and paid upstream are unverified with a real binary; no 0.167.0 wire capture is committed. Proposal below. |

### Proposal: a terminal frame when a native stream ends without one

**Bound.** `responsesNativeStream` (`pkg/gateway/responses_native.go:209-233`)
and `finishRead` (`pkg/gateway/responses_native.go:449-463`). A clean EOF
returns `(nil, true)` and, with no terminal accepted by the relay after tail
recovery, selects the `request.completed` finisher: when the facts commit,
nothing is appended; if completion facts fail, an `accounting_commit_failed`
frame is appended. Tail recovery can close and accept a complete final event
missing only its separator; on an admitted request, an accepted terminal may
be held and released to the client after facts commit. A read failure before
any terminal is not this case; it already gets a
synthesized `response.failed` (see the native table). Two fixtures pin the
wire. `TestResponsesNative_CleanEOFTornTailClosesFrame` drives the full
native handler with `response.created` and one delta line, then a clean EOF,
and asserts exactly two frames and no `response.failed`
(`pkg/gateway/sibling_stream_tail_test.go:1067-1089`).
`TestRelayResponsesSSE_CleanEOFSalvageClosesAndParsesUsage` pins at the relay
that this end is not a drain error (`terminal == ""`, `err == nil`)
(`pkg/gateway/sibling_stream_tail_test.go:1203-1228`). Neither asserts the
settlement: no fixture reviewed asserts `request.completed` for a clean EOF
without a terminal.
`TestResponsesNative_StreamCleanEOF_IsSuccess` pins clean EOF *after* a
terminal, and its captured `request.completed` event (not a durable settlement)
(`pkg/gateway/responses_failure_test.go:374-431`). Both fixtures of the
no-terminal case pin the behaviour this proposal reverses, so both are named
here as expected to change under it: the handler-level test must change, and
the relay unit changes only if the synthesized error is raised inside the
relay.

**Proposal.** When a native stream ends cleanly with no terminal accepted by
the relay after tail recovery, append exactly one gateway-composed
`response.failed` and settle `request.failed`, reusing the drain-failure path
(`finishResponsesStreamDrainFailure`,
`pkg/gateway/responses_native.go:242-261`) and frame writer
(`writeResponsesStreamFailedCode`,
`pkg/gateway/responses_native.go:296-316`).

- **Success example.** The provider sends `response.created` and one delta,
  then closes cleanly. A client that is not the gateway's test writer reads
  exactly one terminal, `response.failed` with `error.code` `server_error`,
  and no `response.completed`.
- **Failure case 1.** The provider sends `response.completed`, then trailing
  bytes or a transport cut. The client reads exactly one terminal, the
  provider's own, and no gateway frame; the ledger keeps `request.completed`
  (`pkg/gateway/responses_native.go:209-216`,
  `pkg/gateway/responses_native.go:427-441`, pinned by
  `pkg/gateway/sibling_stream_tail_test.go:1495-1530`).
- **Failure case 2.** The provider sends `response.completed` and the
  terminal-facts commit fails. The client reads exactly one terminal,
  `response.failed` with `error.code` `accounting_commit_failed`; the withheld
  `response.completed` never reaches it
  (`pkg/gateway/responses_native.go:217-231`). A rig that cannot make the
  commit fail reports this case as not run, never as passed.
- **Independent oracle.** The wire, read by a separate HTTP client process
  that counts terminal names from an SSE `event` field when present, otherwise
  from the JSON data object's `type` member (`response.completed`,
  `response.incomplete` or `response.failed`); and the durable record for the
  run, read through a scoped read-only query. The consumer's request-log projection sets
  neither the event type nor the termination
  (`services/loggerd/consumer/event_mapper.go:635-695`); both are in the
  committed terminal event, `request_terminal_facts.event`, keyed by
  invocation id and carrying its organization
  (`pkg/migrate/migrations/0001_init.up.sql:2720-2730`). Neither read uses
  the gateway's own accounting helpers.

### Proposal: one settlement contract per termination class

**Bound.** `finishDrainFailure` and `drainFailureTermination`
(`pkg/gateway/stream.go:1527-1551`,
`pkg/gateway/stream.go:1630-1638`), `finishResponsesNative`
(`pkg/gateway/responses_native.go:558-623`), `completionTermination`
(`pkg/gateway/completions_endpoint.go:454-459`), and the consumer's
`handleRequestFailedProfile`, `classifyFailedCharge` and
`billablePlanForMode` (`services/loggerd/consumer/stream.go:862-960`).

**Proposal.** Freeze one contract per termination class across both routes —
event type, termination stamp and charge outcome — and pin it with a ledger
oracle. The direction is **undetermined**: either the native cancel becomes
`request.failed` or the translated cancel becomes a completed prefix, and
that is an owner decision; what would settle it is the decision plus the
accounting design record, not more source reading.

- **Success example.** An enforce-mode organization, a priced model, a
  translated stream cancelled after a usage-bearing frame, in a labelled,
  isolated organization observed over a bounded window before and after.
  For the run's invocation there is exactly one committed terminal event
  (`request.failed`, termination `client_cancel`) in
  `request_terminal_facts.event`, exactly one `request_logs` row and
  exactly one positive `settlement_jobs` intent per charged scope, joined
  by organization and invocation
  (`pkg/migrate/migrations/0001_init.up.sql:1800-1850`, `:2026-2044`,
  `:2720-2730`); the controlled
  upstream observed one relay teardown.
- **Failure case 1.** The same cancel on the native route: exactly one
  committed `request.completed` terminal event with termination
  `client_cancel`, exactly one `request_logs` row, and whatever the
  consumer's completed-request rule charges for that usage; that rule is
  not bound here.
  Redelivering the event adds nothing (`ON CONFLICT … DO NOTHING`,
  `services/loggerd/consumer/stream.go:81-92`).
- **Failure case 2.** An upstream break with priced partial usage
  (termination `upstream_error`): zero charge intents; only the absorbed-cost
  metric moves (`services/loggerd/consumer/stream.go:891-892`,
  `services/loggerd/consumer/stream.go:917-921`).
- **Independent oracle.** A scoped read-only SQL over
  `request_terminal_facts`, `request_logs` and `settlement_jobs` keyed by
  the run's invocation id, plus the controlled
  upstream's own count of requests and disconnects. The gateway event stream
  is an input to explain a mismatch, never the expected value.

### Proposal: real-binary acceptance on both routes

**Bound.** `codexExpectedVersion` and `requirePinnedCodex`
(`pkg/gateway/responses_codex_real_test.go:201`,
`pkg/gateway/responses_codex_real_test.go:207-235`), the four real-binary
scenarios (`pkg/gateway/responses_codex_real_test.go:63-175`,
`pkg/gateway/responses_codex_real_test.go:444-665`,
`pkg/gateway/responses_codex_real_test.go:673-751`,
`pkg/gateway/responses_codex_real_test.go:760-919`) and the envelope
assertion `chatResponsesStateless`
(`pkg/gateway/responses_codex_real_test.go:372-389`). The capture fixture is
0.166.0 (`pkg/gateway/testdata/compat/real/manifest.json:47-62`).

**Proposal.** Accept the binary pinned at `codexExpectedVersion` on both
routes against a controllable local upstream through the real gateway
artifact, and commit the 0.167.0 request body as a version-bound capture.

- **Success example.** With the model's provider on the native list and no
  deny policy, `codex exec` at 0.167.0 rides the native route: the controlled
  upstream receives one `/v1/responses` body per turn whose `model` is the
  canonical target, the CLI prints the canned answer, and there is one
  `request.completed` row per turn.
- **Failure case 1.** The binary reports another version: the run is
  reported as not run (the pin skips loudly,
  `pkg/gateway/responses_codex_real_test.go:228-232`), never as passed.
- **Failure case 2.** A continuation id on the wire: the gateway answers 400
  `previous_response_not_supported` and the controlled upstream receives zero
  bodies (`pkg/gateway/responses_endpoint.go:25-28`).
- **Independent oracle.** The controlled upstream's received-request log
  (path, count, body), the CLI's own exit status and last-message file, and
  the `request_logs` rows for the run's request ids. A Codex-shaped JSON
  fixture does not count as the binary.
- **Undetermined.** `previous_response_id` null versus absent on 0.167.0,
  and whether 0.167.0 has a config lever for it: both need the version-bound
  capture and config check this proposal would produce.

## Check

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H "Authorization: Bearer $YABANIN_API_KEY" \
  https://gateway.example.internal/v1/models
```

`200` means the gateway accepted the key. It does not start Codex.
