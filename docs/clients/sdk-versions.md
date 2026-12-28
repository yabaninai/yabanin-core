# SDK source installation and verification

Exact versions the shipped SDKs and client pages are pinned to, with the date
and command each `tested` claim rests on. Gateway-side client-protocol rows
(Codex/Claude Code/OpenCode/Cline/Continue *shaped traffic*) live in
[../compatibility.md](../compatibility.md); this page owns the SDK packages
themselves.

> **Audit 2026-12-28 (AG-C01-01, docs-only).** Every pin and evidence row on
> this page was re-checked against the tree at Core `03121921` without running
> any CLI or SDK. Claims the audit contradicted were corrected in place; rows
> whose pinned version changed since their evidence date were reset to
> `not verified` per the status rules below. The client-protocol half of the
> same audit (Codex CLI, Claude Code, OpenCode, Cline, Continue, Aider, the
> bridge runners) is in
> [compatibility-matrix.md](compatibility-matrix.md) §8.

## Make a first local SDK request

Complete the [quickstart](../quickstart.md) through its successful curl/smoke
check. Keep its gateway API key in `YABANIN_API_KEY` and use the seeded
`mock-model`. These instructions install or import the SDKs from this checkout;
they do not claim that a matching package is published in a registry.

**URL convention:** these Yabanin SDKs append `/v1` themselves. Pass
`http://127.0.0.1:8082` with no trailing slash or `/v1`. An official OpenAI
client generally expects `http://127.0.0.1:8082/v1` instead. Set the URL
explicitly; the SDKs' historical hosted defaults are not a promise that a
hosted account or endpoint is available.

### Python

Use Python 3.9 or newer with venv support. On Debian/Ubuntu, a missing
`ensurepip` error means the matching `python3-venv` package is required.
Install it through your system package manager, then recreate the environment.
From the repository root:

```bash
python3 -m venv .venv-sdk
. .venv-sdk/bin/activate
python -m pip install ./sdks/python
python - <<'PYTHON'
import os
from tokenrouter import Client

client = Client(
    base_url="http://127.0.0.1:8082",
    admin_url="http://127.0.0.1:8086",
    api_key=os.environ["YABANIN_API_KEY"],
)
response = client.chat.completions.create(
    model="mock-model",
    stream=False,
    messages=[{"role": "user", "content": "Hello from the Python SDK"}],
)
assert response["choices"][0]["message"]["content"]
print(response["choices"][0]["message"]["content"])
PYTHON
deactivate
```

Installation downloads declared dependencies. The SDK returns dictionaries;
use dictionary access rather than an official OpenAI client's object syntax.
This synchronous example makes one mock request and exits. It does not call
admin endpoints.

### Node.js

Use a Node.js installation with global `fetch` support. From the repository
root, install the locked development dependencies and compile the SDK before
importing it:

```bash
npm ci --prefix sdks/node
npm --prefix sdks/node run build
node --input-type=module <<'JAVASCRIPT'
import { Client } from './sdks/node/dist/index.js';
const client = new Client({
  baseUrl: 'http://127.0.0.1:8082',
  adminUrl: 'http://127.0.0.1:8086',
  apiKey: process.env.YABANIN_API_KEY,
});
const response = await client.chat(
  [{ role: 'user', content: 'Hello from the Node SDK' }],
  'mock-model',
);
if (!response.choices?.[0]?.message?.content) throw new Error('Missing reply');
console.log(response.choices[0].message.content);
JAVASCRIPT
```

The package's `main` and `types` point to generated `dist/` files. A source
checkout alone is not a built package; do not omit the build step.

### Go

The SDK is a nested module. In your own Go application, use a local `replace`
directive pointing to this checkout's `sdks/go` directory while evaluating
unpublished source. For example, from the repository root:

```bash
SDK_SOURCE="$PWD/sdks/go"
SDK_EXAMPLE="$(mktemp -d)"
(
  cd "$SDK_EXAMPLE"
  go mod init example.com/yabanin-sdk-demo
  go mod edit -require=github.com/reireirei/yabanin/sdks/go@v0.0.0
  go mod edit -replace="github.com/reireirei/yabanin/sdks/go=$SDK_SOURCE"
  cat > main.go <<'GO'
package main

import (
    "context"
    "fmt"
    "log"
    "os"
    "time"
    yabanin "github.com/reireirei/yabanin/sdks/go"
)

func main() {
    client, err := yabanin.New(yabanin.Config{
        BaseURL: "http://127.0.0.1:8082",
        APIKey: os.Getenv("YABANIN_API_KEY"),
    })
    if err != nil { log.Fatal(err) }
    ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
    defer cancel()
    response, err := client.Chat(ctx, yabanin.ChatRequest{
        Model: "mock-model",
        Messages: []yabanin.Message{{Role: "user", Content: "Hello from the Go SDK"}},
    })
    if err != nil { log.Fatal(err) }
    if len(response.Choices) == 0 { log.Fatal("Missing reply choices") }
    fmt.Println(response.Choices[0])
}
GO
  go mod tidy
  go run .
)
```

Expected result for each example is a non-empty mock reply. A `401` usually
means the gateway key is missing or wrong; a `404` can indicate a URL/model
mismatch. Check the quickstart curl request before debugging an SDK. No example
here establishes real-provider or streaming support.

The Node/Python packages also contain analytics and lineage methods. Their
presence and mock tests do not establish a working browser-admin session or
organization authorization flow. A gateway bearer key is not automatically an
admin credential. This first-call guide covers the inference method only.

## Audit 2026-12-28 — CI exercise vs shape-only (AG-C01-01)

Classified against the CI workflows at `03121921` without executing anything.
The root-module CI job runs `go test -race -count=1 -short ./...`
(`.github/workflows/ci.yml:50-51`), so every real-binary e2e is skipped there;
the scheduled quality run (`quality.yml:86`, `quality.py run full`) executes
the `tests` gate without `-short`, which is why the pinned Claude Code binary
is the only client exercised end-to-end on CI. All runners are
`[self-hosted, core-quality]`; Go on them is pinned to a `go1.27.x` check
(`ci.yml:34-39`, `quality.yml:24-29`).

| Client / SDK | Claimed pin (where) | CI installs | CI exercise | Verdict |
|---|---|---|---|---|
| Claude Code | 2.1.331 (`messages_claude_real_test.go:43-44`, digest gate `:203-233`) | yes — `@anthropic-ai/claude-code-linux-x64@2.1.331`, digest-checked (`ci.yml:350-357`, `quality.yml:67-74`) | real-binary e2e without `-short` (`:824`, `:877`, `:960`, `:1063`, `:1160` + oracle controls `:240`, `:614`, `:643`) in the scheduled full profile and PR changed-gates; `-short` jobs skip | **exercised end-to-end** (native Messages, mock upstream, in-memory accounting; translated path fixture-only) |
| Codex CLI | card 0.167.0 (`responses_codex_real_test.go:145`); capture 0.166.0 (`manifest.json:48-53`) | no | real tests skip loudly (`:78-83`, `:151-176`); CI replays the 0.166.0 E2 capture (`compat_real_fixtures_test.go:152`) and synthetic E3 fixtures (`compat_test.go`) | **shape-only** on CI; 0.166.0 E1 recorded off-CI 2026-11-03 |
| OpenCode CLI | capture 1.19.5 (`manifest.json:20`, `:35`); e2e itself unpinned | no | real e2e skips without a binary (`chat_opencode_real_test.go:54-61`); CI replays the 1.19.5 captures | **shape-only** on CI; host 2.6.7 binary (reported) rejects a test flag (`:148`) and has no capture |
| Cline / Continue / Aider | no version pin (`docs/compatibility.md` rows) | no | synthetic fixtures only (`compat_test.go:26-27`, `:25`, `:20-27`) | **shape-only** (Cline/Continue), **unverified** (Aider: no fixture) |
| Cursor CLI (bridge runner) | unpinned; binary override `runners.ts` | no | fake runners only (`node --test`, `Makefile:84-85`) | **unverified** |
| `@openai/codex-sdk` (bridge) | 0.153.0 (`services/subscription-bridge/package.json:15-17`) | `npm ci` in bootstrap only | fake-runner contract/listen/runners tests | **shape-only**; real SDK execution unverified |
| Go SDK | `go 1.25`, toolchain `go1.27.5`, go-openai v1.41.2 (`sdks/go/go.mod`) | runner Go = go1.27.x; no `ci.yml` job for the nested module | quality `go-sdk` leaf only (`quality.py:184-186`, `Makefile:369-370`): PR changed-gates + scheduled full profile; mock `httptest` | **shape-only** (mock upstream; no live-gateway run) |
| Node SDK | 0.1.0; peer `openai ^4.50.0` (`sdks/node/package.json`) | Node 22 floating (`ci.yml:280-284`); `npm ci` from lockfile | `node-sdk` job (`ci.yml:270-293`) + quality leaf; `fetch` stubbed | **shape-only** (no real socket) |
| Python SDK | 0.1.0; `openai>=1.40`, `httpx>=0.27` (`sdks/python/pyproject.toml:13-14`) | Python 3.12 floating (`ci.yml:258-262`); `pip install -e ".[test]"` | `python-sdk` job (`ci.yml:248-268`) + quality leaf; `respx` mock transport | **shape-only** (no live-gateway run) |

Dependabot pending (open 2026-12-28, none merged; each merge invalidates the
matching row until re-verified): **#176** `@openai/codex-sdk` 0.153.0 →
0.180.0 (bridge); **#124** go-openai 1.41.2 → 1.44.0 (sdks/go); **#173**
python `openai` floor → `>=3.76.1`; **#119** `httpx` floor → `>=0.29.0`;
**#37** `flit-core` 4.1.0 → 4.2.0 (build system); **#118** vitest 4.1.12 →
5.1.2; **#174** msw 2.15.0 → 3.0.13; **#175** vite 6.4.6 → 8.4.6; **#157**
typescript 5.9.3 → 7.1.2 (last four: sdks/node). Other open dependabot PRs
(web/dashboard, web/site, root go modules, docker base image, actions) are
outside this page's scope.

## Historical verification records

The rows below preserve checks recorded by earlier development work. They are
not fresh verification of this documentation change, the latest checkout, or
your deployment. Installation examples above still require the local acceptance
check described there. Compare each recorded dependency version with your
checkout before treating its result as applicable.

### Status rules (read before citing any green row)

- A `tested` row is bound to the exact triple **(version, date, command)** in
  its Evidence column. Evidence level here is **offline unit test against an
  in-process mock** (`httptest`, `vi.stubGlobal(fetch)`, `respx`) unless a row
  says otherwise — it is not a live-gateway or live-upstream run.
- **Updating any version invalidates the row.** A dependency, toolchain or SDK
  version change resets that row to `not verified` until the listed command is
  re-run and this page is re-dated. An old green badge is never a guarantee for
  a new version: if the date does not match the shipped version, the row is
  stale by definition.
- Missing evidence is `not verified` (or `source-reviewed` where only code was
  inspected). Absence of a failing test is not a pass.
- Re-verification is cheap: every `tested` command below runs offline in
  seconds with no network or credentials.

Historical matrix verification date: **2026-10-28** (environment: darwin/arm64,
go1.27.3, node v26.10.0, npm 11.19.1).

## Go SDK — `github.com/reireirei/yabanin/sdks/go`

Audit 2026-12-28 corrections: the module now pins **toolchain `go1.27.5`** (not
`go1.27.3` as the 2026-10-28 record says) and **`go.sum` is committed** (2
lines, the `go-openai` v1.41.2 hashes), contradicting the recorded
"no `go.sum`" limitation. The test suite grew from the recorded 6-case run to
30 test functions in 7 files (`compat_extensions_*`, `compat_joint_*`,
`compat_openai_*`, `yabanin_test.go`); per the status rules the 2026-10-28
`tested` row is invalidated and stands as history only. The package surface is
still chat-only (`yabanin.go`: `Client.Chat`; no spend/lineage helpers).

| Component | Version | Pin source | Endpoint | Evidence (date) | Status | Limitations |
|---|---|---|---|---|---|---|
| Go SDK module | module `sdks/go`, `go 1.25`, toolchain `go1.27.5` | `sdks/go/go.mod:1-7` | `POST /v1/chat/completions` only | `go test ./... -count=1` — 6 PASS, 1 design-skip, exit 0 (2026-10-28, go1.27.3 darwin/arm64) | not verified (stale) | Recorded run predates the go1.27.5 toolchain and the grown suite; not re-run by the 2026-12-28 audit. Mock upstream only (`httptest`); no live gateway/upstream run. Package surface still chat-only; no `spend`, no lineage helpers. |
| `github.com/sashabaranov/go-openai` | v1.41.2 | `sdks/go/go.mod:7`; hashes in `sdks/go/go.sum` | — (never imported by `yabanin.go`) | tests import it as a decode-tolerance oracle (`compat_extensions_test.go:9-13`, `compat_joint_boundary_test.go:30`, `compat_joint_recovery_test.go:32`); suite not re-run in the 2026-12-28 audit | source-reviewed | No longer "declared but unused": the **test suite** uses the exact pin as a third-party wire-compat oracle. Package code still never imports it. Open dependabot PR #124 bumps 1.41.2 → 1.44.0 (pending 2026-12-28). |

Symbols pinned by the tests: `Config`, `ConfigFromEnv`, `Client`, `New`,
`Client.BaseURL`, `Client.APIKey`, `Message`, `ChatRequest`, `ChatResponse`,
`Client.Chat`, `truncate`. Behavior pinned: bearer auth header, 401/non-2xx
surfaces as a Go `error` carrying status + verbatim error envelope (never
decoded into a completion), `YABANIN_*` env with `TOKENROUTER_*` legacy
fallback, saas/on-prem base-URL defaults.

## Node SDK — `@yabanin/tr-node` 0.1.0

Audit 2026-12-28 corrections: the dev toolchain moved since the 2026-10-28
record — declared **`vitest ^4.1.0` (lockfile 4.1.12**, recorded run was
1.6.1) and a new **`vite ^6.4.4` dev dependency (lockfile 6.4.6)**; the suite
is now 15 cases in 4 files (`api_paths`, `client`, `contract_parity`,
`ext_pass_through`), not the recorded 7. Per the status rules the recorded run
is invalidated and stands as history only. CI runs this suite as the
`node-sdk` job (`.github/workflows/ci.yml:270-293`, Node 22 floating minor,
`npm ci` from the committed lockfile, `npm test`), skipped on dependabot PRs
without the `full-ci` label; `fetch` is stubbed there, so that coverage is
shape-only, never a socket run. The package still declares no `engines` field.

| Component | Version | Pin source | Endpoint | Evidence (date) | Status | Limitations |
|---|---|---|---|---|---|---|
| Node SDK package | 0.1.0 | `sdks/node/package.json:3` | `POST /v1/chat/completions`; `GET /api/analytics/savings`; `GET /api/lineage/{id}`; `POST /api/lineage/{id}/verify` | `vitest run` — 7/7 PASS, exit 0 (2026-10-28, node v26.10.0, vitest 1.6.1) | not verified (stale) | Recorded run predates vitest 4.x and the grown suite; not re-run by the 2026-12-28 audit. CI `node-sdk` job re-runs it on Node 22 with `fetch` stubbed (`vi.stubGlobal`) — shape-only, no real socket. `dist/` is gitignored while `main`/`types` point at `dist/index.js`: a consumer must build first; install from source as shown above. No `engines` field declared. |
| `openai` (peer) | declared `^4.50.0` (`package.json:12-15`); lockfile-resolved **4.104.0** | `package.json` peerDependencies; `package-lock.json` (lockfileVersion 3) | — (never imported by `src/`) | lockfile inspected (2026-12-28); `src/` uses global `fetch` | source-reviewed | **Declared but unexercised**: no `src/` or `test/` import of the peer. Widest-installed combination is 4.104.0; the `^4.50.0` floor is not separately verified. |
| `typescript` / `vitest` / `vite` / `msw` (dev) | `^5.4.0` → 5.9.3 / `^4.1.0` → 4.1.12 / `^6.4.4` → 6.4.6 / `^2.3.0` → 2.15.0 | `package.json:16-19`; `package-lock.json` | — | lockfile inspected (2026-12-28); none re-run in the audit | source-reviewed | vitest 4.1.12 replaces the recorded 1.6.1; `vite 6.4.6` was added after the 2026-10-28 record. `msw` installed but unused by tests (still true). `npm run build` (tsc) not run in the audit — `dist/` output unverified. |

Symbols pinned by the tests: `Client` (`chat`, `spend`), `LineageHelper`
(`get`, `verify`), config consts `BASE_URL`/`ADMIN_URL`/`API_KEY` (`YABANIN_*`
canonical, `TOKENROUTER_*` legacy fallback). Behavior pinned: non-2xx throws
with status + body text, exact URL shapes incl. `?days=N` query.

## Python SDK — `tokenrouter` 0.1.0

Audit 2026-12-28: all pins are unchanged from the 2026-10-28 record; the suite
grew to 30 test functions (`test_client.py` 13, `test_config.py` 13,
`test_contract_parity.py` 4 — the parity file post-dates the recorded run).
CI runs this suite as the `python-sdk` job
(`.github/workflows/ci.yml:248-268`, Python 3.12 floating patch, `pip install
-e ".[test]"`, `python -m pytest -q`), skipped on dependabot PRs without the
`full-ci` label; the transport is mocked (`respx`), so that coverage is
shape-only, never a live-gateway run.

| Component | Version | Pin source | Endpoint | Evidence (date) | Status | Limitations |
|---|---|---|---|---|---|---|
| Python package | 0.1.0 (`__version__`) | `sdks/python/pyproject.toml:7` | `POST /v1/chat/completions`; `GET /api/analytics/savings`; `GET/POST /api/lineage/{id}(/verify)` | 29 test cases executed via `PYTHONPATH=sdks/python python3 -m pytest tests -q` → **29/29 PASS, 2.74s** (2026-10-28, post-review; pytest 9.1.1, httpx 0.28.1, respx present; `openai` not required — never imported) | pass (mock transport) | Recorded count predates `test_contract_parity.py` (suite is now 30 functions); not re-run by the 2026-12-28 audit. CI `python-sdk` job re-runs it on Python 3.12 with `respx` mocks — shape-only. `requires-python >=3.9` floor unexercised on other interpreters; no lockfile (see `httpx` row). Re-run: `PYTHONPATH=sdks/python python3 -m pytest sdks/python/tests -q`. |
| `httpx` | floor `>=0.27` — **no lockfile** | `sdks/python/pyproject.toml:14` | transport for all endpoints | manifest inspected (2026-12-28) | source-reviewed | No `requirements.txt`/lock file committed: the resolved runtime version is environment-dependent and cannot be cited as tested. Open dependabot PR #119 raises the floor to `>=0.29.0` (pending 2026-12-28). Lockfile/pin decision is a follow-up. |
| `openai` | floor `>=1.40` | `sdks/python/pyproject.toml:13` | — (never imported by the package) | `rg openai sdks/python/tokenrouter/` → docstring only (`tokenrouter/client.py:68`) (2026-12-28) | source-reviewed | **Declared but unused**; the SDK is httpx-based. Open dependabot PR #173 raises the floor to `>=3.76.1` (pending 2026-12-28). Follow-up: drop or actually build on it. |

Symbols covered by the recorded Python tests: `Config`, `config_from_env`,
`Client` (`spend`, `chat.completions.create`), `LineageHelper` (`get`,
`verify`), TP-23 precedence matrix (explicit arg → `YABANIN_*` → legacy
`TOKENROUTER_*` → deployment defaults; empty env = absent; whitespace never
trimmed).

## Client pages (docs/clients/)

Each page documents one client against the gateway and states its own
verification level; the gateway-side rows and evidence dates live in
[../compatibility.md](../compatibility.md).

| Page | Client-facing endpoint | Pinned version / config | Evidence date (per matrix) | Status | Limitations |
|---|---|---|---|---|---|
| [codex.md](codex.md) | `POST /v1/responses` | card pin codex-cli **0.167.0** (`pkg/gateway/responses_codex_real_test.go:145`); wire capture **0.166.0** (`pkg/gateway/testdata/compat/real/manifest.json:48-53`); `wire_api="responses"` | real-binary e2e 2026-11-03 on 0.166.0, recorded off-CI (see client page, snapshot `af1e8e6f`) | shape-only on CI | No workflow installs a codex binary, so the real e2e skips loudly on every CI runner; CI coverage is the 0.166.0 E2 replay plus synthetic fixtures. The 0.167.0 re-verification named by the codex.md snapshot is not recorded in this tree. Mock upstream only; paid-upstream run not covered. `previous_response_id` → 400 everywhere (stateless). Dropped fields announced via `X-Yabanin-Unsupported`. |
| [claude-code.md](claude-code.md) | `POST /v1/messages`, `POST /v1/messages/count_tokens` | Claude Code **2.1.331**, digest-gated (`pkg/gateway/messages_claude_real_test.go:43-44`); `anthropic-version: 2023-06-01` header | real-binary e2e 2026-12-01 recorded in `docs/compatibility.md`; CI-installed | exercised end-to-end (CI, native, mock upstream) | The only client CI actually installs and runs (`ci.yml:350-357`, `quality.yml:67-74`), and only outside `-short` (scheduled full profile / PR changed-gates). Native routing only; translated path is fixture-level. No durable-ledger read-back, no paid upstream. Translation drops `thinking`, hosted tools, `cache_control`. |
| [opencode.md](opencode.md) | `POST /v1/chat/completions` | E2 capture **1.19.5** (`pkg/gateway/testdata/compat/real/manifest.json:20`, `:35`); real e2e requires any `opencode` binary | capture 2026-11-03; recorded e2e loop 2026-11-02 on 1.19.5 (matrix §4.7) | shape-only on CI | No CI install, so the real e2e skips on runners. Host gap: the development host's OpenCode CLI 2.6.7 (reported by the coordinating session; not run in this audit) rejects a flag the e2e passes (`--print-logs --log-level DEBUG`, `chat_opencode_real_test.go:148`) and has no protocol capture — per manifest rules any newer client invalidates the 1.19.5 rows until recaptured. |
| [cline.md](cline.md) | `POST /v1/chat/completions` | no version pin | fixture 2026-09-30; streaming fixture 2026-10-12 | shape-only | No pin anywhere in source, so no per-version claim; live Cline session unverified. |
| [continue.md](continue.md) | `POST /v1/completions` (FIM), `POST /v1/chat/completions` | no version pin | fixture 2026-09-30 | shape-only | Completions row is fill-in-the-middle only, not chat; live Continue process unverified. |

Native Gemini ingress (`generateContent`/`streamGenerateContent`) is deferred
in this preview and therefore has **no row here or in the
compatibility matrix**; the client-facing protocol scope is OpenAI Chat
Completions, OpenAI Responses and Anthropic Messages. Conversation
continuation via `previous_response_id` is unsupported with a clear 400 ;
clients resend full history.

## Cross-SDK endpoint coverage

| Endpoint | Go | Node | Python |
|---|---|---|---|
| `POST /v1/chat/completions` | ✓ `Client.Chat` | ✓ `Client.chat` | ✓ `chat.completions.create` |
| `GET /api/analytics/savings` | — | ✓ `Client.spend` | ✓ `Client.spend` |
| `GET /api/lineage/{id}` | — | ✓ `LineageHelper.get` | ✓ `LineageHelper.get` |
| `POST /api/lineage/{id}/verify` | — | ✓ `LineageHelper.verify` | ✓ `LineageHelper.verify` |
| `POST /v1/responses`, `POST /v1/messages`, `POST /v1/completions` | — | — | — (client-page territory; no SDK method) |

Limitations: the Go SDK is chat-only (no admin control-plane methods); no SDK
exposes Files/Batches, media or streaming helpers; SDK surface is a
convenience slice, not the full documented API (consult the API contract and OpenAPI for the broader surface). Unsupported-field behavior is documented per route in the
[compatibility matrix](../compatibility.md). Provider-side integrations are
separate from this client SDK matrix.

## Follow-ups recorded (not done here)

Updated 2026-12-28 by the AG-C01-01 audit; none of these were done by it.

1. ~~Remove or exercise the three declared-but-unused dependencies~~ —
   go-openai is now exercised by the Go SDK test suite as a decode-tolerance
   oracle (see the Go row); the node `openai` peer and python `openai`
   dependency remain declared but unexercised. Dependency changes still need
   license review and fresh verification.
2. Add a Node `engines`/CI pin and verified release packaging. The source
   build step is documented above; it does not establish registry publication.
   CI currently runs the suite on a floating Node 22 minor.
3. Python: add a lockfile or exact-pin dev requirements. (Suite executed
   post-review 2026-10-28: 29/29 PASS; see the Python row above.)
4. Go: mirror `spend`/lineage helpers for parity, or document chat-only scope
   in README (no README exists today).
5. Mirror SDK rows into `docs/compatibility.md` by the matrix owner once any
   row above graduates from mock-level evidence.
6. Re-date the Go and Node SDK rows: their pins/toolchains changed after the
   2026-10-28 records (Go toolchain go1.27.5 + grown suite; Node vitest 4.x +
   grown suite). Re-run the offline suites listed in each row — no live
   gateway needed.
7. Codex CLI: record 0.167.0 evidence in this tree (the codex.md snapshot
   names a 2026-11-09 re-verification, but no 0.167.0 record lives here), or
   re-pin the card to a version with in-tree evidence.
8. OpenCode: recapture the protocol for the installed 2.6.7 CLI and fix the
   flag the e2e passes that it rejects; until then the 1.19.5 capture stays
   the only wire evidence and the real e2e cannot run on the dev host.
