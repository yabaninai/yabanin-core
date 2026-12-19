# Claude Code

Point Claude Code at the gateway Messages API. The
[compatibility matrix](compatibility-matrix.md#45-claude-code-native-messages)
distinguishes the real-client mock-upstream evidence from full qualification.

## Real-binary evidence

The real-binary suite uses Claude Code 2.1.331
from `@anthropic-ai/claude-code-linux-x64`. The provisioning steps in
`.github/workflows/ci.yml` and `.github/workflows/quality.yml` install that
version, verify executable SHA-256
`4c00839cf46beb2b38ec310105f2d538f7f9321fe46c636299b74bcab94626b1`, and export
its path as `YB_CLAUDE_BIN`. In `pkg/gateway/messages_claude_real_test.go`,
`requirePinnedClaude` checks the same digest before executing the binary,
then checks `--version` against `claudeExpectedVersion`. The real-binary
cases skip if `YB_CLAUDE_BIN` is unset or Go runs in `-short` mode.

The `TestMessages_ClaudeCLI_RealE2E_*` cases drive the gateway on a loopback
port using native Messages routing (`provider=anthropic`) to a scripted
mock. They exercise:

- Streaming round trip: the scripted reply reaches the client in exactly
  one upstream request.
- Buffered reply: in the suite, the pinned CLI sends `stream:false` only
  after a scripted 404 on its streaming request. That failed dispatch records
  zero usage; the buffered reply takes a second dispatch. A one-request
  buffered round trip is not demonstrated.
- Denied tool: with an org deny policy on `Bash`, the call is stripped,
  the command never executes and the client ends on the surviving text.
- Truncated stream after a closed tool block: only the cut, not the uncut
  control, reports an API error in `stream-json` output. The CLI executes
  the delivered tool once and sends a new tool-result turn. The SDK retry
  counter stays at zero; this is not a retry of the interrupted request.
- Broken relay control: the scripted recipient refuses requests when the
  forwarder removes `max_tokens` or renames `messages`; the CLI does not
  receive the scripted answer.
- Accounting: the streaming/fallback, denied-tool and truncated follow-up
  cases correlate emitted gateway events with terminal facts in an in-memory
  invocation store, using the admitted invocation ID.

This evidence does not establish fidelity against a real native or paid
Anthropic upstream, durable ledger persistence or read-back, or rights to
use a personal-subscription login. The suite uses a test gateway token in
`ANTHROPIC_AUTH_TOKEN`, not an Anthropic account login.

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
- In the real-binary success cases, the upstream assertions check the
  literal `messages` and integer `max_tokens` members, model mapping,
  explicit stream flag, Bash tool definition, and prompt text. A passing
  package result alone is not evidence that the real binary ran; check that
  the named cases passed rather than skipped.

## Check

```bash
curl -sS -o /dev/null -w '%{http_code}\n' \
  -H "x-api-key: $ANTHROPIC_AUTH_TOKEN" \
  -H "anthropic-version: 2023-06-01" \
  https://gateway.example.internal/v1/models
```

`200` means the gateway accepted the key. It does not start Claude Code.
