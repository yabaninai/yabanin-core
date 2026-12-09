# Claude Code

Point Claude Code at the gateway Messages API. The live Claude Code CLI is
`not verified` in the [compatibility matrix](../compatibility.md): a real
Claude Code binary e2e was observed on 2.1.331 (2026-12-01, npm
`@anthropic-ai/claude-code`, executable SHA-256
`4c00839cf46beb2b38ec310105f2d538f7f9321fe46c636299b74bcab94626b1`)
driving the gateway on a live port against a local mock upstream
(`TestMessages_ClaudeCLI_RealE2E_*`, gated on `YB_CLAUDE_BIN`), and that
run is partial evidence, not a verification — no accounting row was read
back from a durable ledger, the client has no one-request buffered round
trip, and it does not retry a truncated stream. What that run shows, and
what it does not:

- Streaming round trip: the scripted reply reaches the client in exactly
  one upstream request.
- Buffered reply: the 2.1.331 CLI never sends `stream:false` first. It
  reaches that format only through its own non-streaming fallback, which
  the test triggers with a scripted 404 on the streaming request (one
  failed, zero-usage dispatch). A one-request buffered round trip is not
  demonstrated.
- Denied tool: with an org deny policy on `Bash`, the call is stripped,
  the command never executes and the client ends on the surviving text.
- Truncated stream after a closed tool block: the client records the cut
  as an API error message (visible in its `stream-json` output; the plain
  `-p` stdout shows only the final answer, modulo surrounding whitespace)
  and does not retry the interrupted
  request (its SDK retry counter stays at 0); it executes the delivered
  tool once and continues with a new tool-result turn. A client retry is
  not demonstrated.
- Accounting: observed in-process as the gateway's emitted events and the
  terminal facts handed to its invocation store, which is in-memory in the
  test. No row is read back from a durable ledger, and no paid upstream
  was run.

Anthropic does not officially support Claude Code with non-Claude models.

## Config

```bash
export ANTHROPIC_BASE_URL='https://gateway.example.internal'
export ANTHROPIC_AUTH_TOKEN='yb_…'
```

For a translation route to a model that is not Claude, also set:

```bash
export CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1
export CLAUDE_CODE_ATTRIBUTION_HEADER=0
```

Choose the model with an alias from the gateway registry, or with:

```bash
export ANTHROPIC_MODEL='claude-sonnet-4-6'
export ANTHROPIC_DEFAULT_SONNET_MODEL='claude-sonnet-4-6'
export ANTHROPIC_DEFAULT_HAIKU_MODEL='claude-haiku-4-5'
export ANTHROPIC_DEFAULT_OPUS_MODEL='claude-opus-4'
```

Model discovery:

```bash
export CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1
```

Discovered ids must contain `claude`. Register aliases such as
`claude-sonnet-4-6` that point at the registry model you actually run.

## Endpoint

`POST /v1/messages`. With `provider=anthropic` the request goes upstream
in the native Messages format: request fields the gateway does not model
(such as `thinking` and `cache_control`) are preserved, but the request is
not forwarded byte for byte — the `model` member is replaced with the
routed upstream model and the body re-encoded (`pkg/upstream/client.go`,
`OverrideModelRaw`), after the pre-upstream policy pipeline may have
rewritten it (`pkg/gateway/messages_native.go`, `policyPreUpstream`). A
successful non-stream reply that organization policy leaves unmodified —
no denied block removed, no output mask applied — is forwarded
byte-identically. For an organization with a tool deny rule or a
declared-args rule, an upstream `200` reply that is not a message the
gate can read is answered `502` `api_error` with the message
`upstream response undecodable (<member>)` and `X-Should-Retry: false`:
not a JSON object, a `content` member that is not an array, a content
block the gateway cannot read, or a decision-bearing member (`content`,
`stop_reason`, a block's `type`, `name` or `input`) spelled more than
once; the reply's `content` or `stop_reason` spelled under a case fold
(`Content`) is undecodable the same way, because the block array is read
by the exact key (`pkg/gateway/messages_native_toolgate.go`,
`nativeMessageBlocks` and `nativeBlockAllowed`). A missing or `null`
`content` in the exact spelling carries no block and passes. The output
was already produced, so the request is recorded
as failed and a retry pays again. A reply the policy refused keeps the
`400` policy-deny envelope. Any other provider is translated into chat
completions. `POST /v1/messages/count_tokens` forwards to the provider for
`anthropic` models; other models get a bytes/4 estimate announced by the
`X-Yabanin-Estimated: true` response header.

Native Anthropic forwarding sends `anthropic-version` upstream (`2023-06-01`
when your request omits it), forwards `anthropic-beta` and
`anthropic-workspace-id` when set, and sends no beta header otherwise. On a
successful reply it relays the provider `request-id`, `retry-after`,
`x-should-retry` and `anthropic-ratelimit-unified-*` headers; on an
upstream error it additionally relays the provider `Content-Type`. Other
provider response headers are not relayed.

## Bring your own provider key (BYOK)

Your org admin adds the upstream provider key once in the admin console
(**Settings → Provider keys** — see [BYOK](../byok.md)). When the model routes
through the org credential, the client needs no changes: keep the `yb_…`
gateway key above and the gateway authenticates upstream with the org key.

## Limits

- Translation drops `thinking`, hosted tools, and `cache_control`.
- Org tool policies gate the model's tool calls on both routes: deny
  policies strip denied calls on the translated route, and native Anthropic
  mode strips denied `tool_use` blocks from the reply (buffered and
  streaming) while keeping the surviving call indices contiguous and
  rewriting a stranded `tool_use` finish to `end_turn`. On the stream both
  rewrites read by the exact key (`index` for the renumbering, `delta` and
  `stop_reason` for the finish): one spelled only under a case fold is not
  renumbered or rewritten.
- On the streaming route the gate holds an allowed `tool_use` block until
  its `content_block_stop` and checks the complete input against
  declared-args rules, so a call that check denies never reaches the
  client, not even partially, and a `tool_use` declaration the policy
  refuses is never released under either reading of a block start — the
  frame's event line, or its payload `type` naming `content_block_start` —
  whether it decodes the block or cannot read the payload at all (see the
  stream-end item below). On a block start event line the gate reads a
  payload as a `tool_use` declaration when the block's `type` reads as
  `tool_use`, or when it cannot read the payload, or that `type`,
  through; a payload it can read that carries the string `tool_use`
  without such a block — a finish whose `stop_reason` is `tool_use`, or a
  block of another type — declares nothing and is not refused as a
  declaration. Allowed tool input therefore arrives
  later than the upstream sends it; keepalive comments still pass
  immediately.
- The gate fails closed. It drops an allowed call instead of releasing it
  unchecked when the stream is cut, stalls or ends before the block stops,
  when the request's duration limit passes, when a malformed or overlapping
  frame arrives inside the block, or when the held input crosses its bounds
  (8 MiB of arguments, 16 MiB of frames). Each drop is logged and counted
  under `gateway_silent_failures_total` (place `native_toolgate_hold`), and
  the finish rewrites to `end_turn` when no other call survived and its
  `delta` and `stop_reason` carry the exact spelling; one spelled only
  under a case fold is not rewritten.
- The gate ends a stream when it can no longer tell which frames to withhold
  or renumber: more than 262 144 denied blocks left unclosed, as many removed
  blocks, a `tool_use` declaration whose `index` it cannot read, or a frame
  whose non-empty payload it cannot read through (for example a leading byte
  order mark, nesting past its decoder's limit, or a `NaN`/`Infinity`
  literal), whatever event line carries it: a content block event,
  `message_delta`, `message_stop`, `error`, `ping`, an unknown event or no
  event line. Such a frame is never forwarded. On a content block event the
  gate can still swallow it instead, with an allowed run whose drop the
  frame caused or with a denied run that has not reached its stop; under
  every other event line it always ends the stream, and an allowed run held
  at that moment is dropped with it. The gateway then closes every open
  content block with a synthesized `content_block_stop` and ends the stream
  with one `error` event (`api_error`, `stream interrupted`; when the
  withheld frame was the upstream's own `message_stop` or `error`, it takes
  that terminal's place), counted under `gateway_silent_failures_total`
  (place `native_toolgate_stream_end`; an unreadable payload counts under
  the `unreadable_tool_use_index` reason).
- Protocol-fault behavior (denied tool, upstream 429, malformed or
  truncated SSE, unknown event fields, idle timeout after acceptance) is
  pinned by gateway acceptance controls against a local mock upstream:
  the retry owner is the client — the gateway dispatches exactly one
  upstream request per client request and never re-dispatches on its own.
- Fixture coverage complements the real-binary controls: the real-binary
  e2e runs only when `YB_CLAUDE_BIN` resolves to the documented executable
  (other bytes fail the run; unset skips with an explicit not-run reason —
  the package still exits 0, so require the named cases to pass, not just
  a green `go test`). Every case asserts the CLI's final stdout after
  trimming surrounding whitespace, and the typed upstream request bodies:
  the literal `messages` and `max_tokens` members (the token limit an
  integer), the model mapping, an explicit stream flag, the Bash tool
  entry, and the user's prompt as the last text block of the first user
  turn, on the streaming, fallback and buffered dispatches alike. A
  known-red control (`_WireOracleRejectsBrokenRequest`) breaks each of
  those two members between the client and the gateway and requires the
  scripted upstream to refuse every such relay. The run-local execution
  counter is asserted by the three tool cases (`_DeniedTool`,
  `_TruncatedStreamFollowUp`, `_TruncatedStreamClientObservation`), the SDK
  retry counter at the gateway edge only by the two truncated-stream cases,
  and the in-process accounting events and invocation-store terminal facts
  by every case except `_TruncatedStreamClientObservation`.

## Check

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H "x-api-key: $ANTHROPIC_AUTH_TOKEN" \
  -H "anthropic-version: 2023-06-01" \
  https://gateway.example.internal/v1/models
```

`200` means the gateway accepted the key. It does not start Claude Code.
