# `yb harness`

`yb harness` connects a local client tool to the gateway without writing the
API key into the tool's config.

| Command | Effect |
| --- | --- |
| `yb harness list` | Tool, support, install, config path, connected or drift |
| `yb harness connect <tool>` | Plan, diff, then apply. `--yes` skips the prompt. A non-TTY without `--yes` changes nothing. `--dry-run` prints the planned file diff and warnings and writes no local state: no config edit, no journal transaction, no session-mode persistence, even with `--yes` (`pkg/trcli/harness.go:117-153`, `:160-175`). It is not offline: it first resolves the gateway URL, calls `GET /v1/models` and posts an empty `{}` probe with the default credential to `/v1/responses` when Codex is selected and to `/v1/messages` when Claude Code is selected; no other tool gets an endpoint probe. It may print `already connected` (`pkg/trcli/harness.go:436-506`, `pkg/trcli/harness.go:145-147`). Those probes are authenticated gateway requests and can touch server-side last-used state (`pkg/gateway/auth.go:133-144`) |
| `yb harness disconnect <tool>` | Roll the last applied edit back |
| `yb harness status` | Applied transactions and drift |
| `yb harness doctor <tool>` | Check the config and the gateway. The key is not printed |
| `yb harness key --tool <tool>` | Print the key for `apiKeyHelper` or `auth.command` |

Codex, Claude Code, OpenCode, Continue, Aider, and the shell are edited
inside managed blocks:

```
# >>> yabanin:<tool>:<block> (managed by `yb harness`; undo: `yb harness disconnect <tool>`) >>>
# <<< yabanin:<tool>:<block> <<<
```

A conflicting top-level Codex line is commented as `# yabanin-disabled:` and
restored on disconnect. Continue and Aider require `--experimental`. Cursor,
Cline, Roo, Kilo, Zed, JetBrains, Copilot, and Gemini CLI are listed with a
reason and are not edited.

The key is a helper command or an env reference such as `{env:YABANIN_API_KEY}`.
Backups under `~/.yabanin/harness` are mode `0600`.

## Session keys

`yb harness connect <tool> --session [--session-ttl 8h]` stores
`harness.<tool>.session` in `~/.yabanin/config.json`. After that,
`yb harness key --tool <tool>` first resolves the parent credential. In session
mode it returns a matching cached `ybs_` key only when more than ten minutes
remain before expiry; otherwise it mints a new key. Labels are the profile's
static labels, the git checkout of the helper's working directory, and
`.yabanin.yml`. The helper attempts to cache a newly minted key under
`~/.yabanin/sessions` (directory `0700`, files `0600`); cache writing is best
effort and does not prevent returning the new key. If minting fails, the parent
key is printed to stdout and a warning to stderr so the tool keeps working.
`yb logout` attempts to remove the local session cache; it does not revoke a
session key at the gateway. A key can be revoked before its TTL; a cached key
is not checked for revocation by the helper before it is returned.

Claude Code caches the helper for five minutes
(`CLAUDE_CODE_API_KEY_HELPER_TTL_MS`). Codex refreshes on
`refresh_interval_ms` (five minutes). A branch change is therefore visible
only after that delay. The labels are computed in the helper process's
working directory. A check against the installed Claude Code and Codex
helpers was not run in this change; the cache key includes the encoded
label set, so a different branch produces a different file.

## Key modes and mode migration (proposed contract)

A tool helper resolves one of two key modes (`harnessKey`,
`pkg/trcli/session_harness.go:27-83`). Source anchors are `path:line` ranges
at revision `af1e8e6f`.

**Effective credential.** The credential that actually reaches the tool is
resolved like this:

- The **parent credential** is whatever `lookupAPIKey(ctx, "default")`
  returns: the `YABANIN_API_KEY` environment variable when it is set, and only
  otherwise the credential-store entry named `default`
  (`pkg/trcli/harness.go:559-575`). The store is whichever the current
  platform opens — on Linux `secret-tool` when installed, else the file
  fallback (`pkg/trcli/credstore/secrettool_linux.go:4-9`) — and the
  profile's `key_ref` is not consulted. "The profile's stored API key" is
  therefore not a safe description of the parent credential.
- **parent mode** (the default) returns the parent credential
  (`pkg/trcli/session_harness.go:40-43`).
- **session mode** does not always mint, and has three ends.
  - *Cache hit.* It returns a cached `ybs_` key when one exists for the
    tool, exact resolved gateway string and label set and more than ten
    minutes remain before it expires (`pkg/trcli/session_harness.go:62-64`,
    `pkg/trcli/session.go:26`, `:216-229`). The cache is keyed by tool,
    raw gateway string and encoded labels, never by the parent
    (`pkg/trcli/session.go:207-214`),
    and a cached entry records no parent (`pkg/trcli/session.go:200-205`). A
    key cached under an earlier `YABANIN_API_KEY` therefore stays in use
    after that variable changes; the current parent lookup says nothing
    about which credential minted it. A locally eligible cached key may have
    been revoked at the gateway before expiry.
  - *Mint.* Otherwise it mints one from the parent credential and attempts to
    cache it. A cache-write error does not prevent returning the minted key
    (`pkg/trcli/session_harness.go:65-82`, `pkg/trcli/session.go:231-236`).
  - *Fallback.* When the working directory, the label set, the cache path
    or the TTL cannot be resolved, or the mint fails, it returns the
    **parent credential** and prints a warning on stderr
    (`pkg/trcli/session_harness.go:46-78`,
    `pkg/trcli/session_harness.go:85-88`).

  A failed parent lookup, home resolution or config load returns an error
  instead (`pkg/trcli/session_harness.go:28-39`).

**Effective target.** `--gateway-url` when given, else `YABANIN_GATEWAY_URL`
when set, else the `default` profile's stored URL
(`pkg/trcli/harness.go:365-378`, `pkg/trcli/login.go:266-273`); that value
is what the tool is configured with (`pkg/trcli/harness.go:423-424`). The
session key helper resolves its own target and never consults the flag:
`YABANIN_GATEWAY_URL` when set, else the stored URL
(`pkg/trcli/session_harness.go:54-58`). It mints against that value
(`pkg/trcli/session_harness.go:73-75`, `pkg/trcli/session.go:54-77`) and keys
the session cache with it (`pkg/trcli/session_harness.go:58`). So the tool is
configured with the flag-first value while a session key, when one is
minted, is minted against the helper's value. Two raw strings that differ
do not prove two destinations for the rendered Codex configuration and mint:
the tool's `base_url` is normalized by `withV1`
(`pkg/clientconfig/codex.go:18-24`, `pkg/clientconfig/render.go:10-16`)
and the mint URL by `sessionBase` (`pkg/trcli/session.go:54-58`), so
`https://gw.example` and `https://gw.example/v1/` name the same gateway in
both roles. This does not describe the separate connect probes, which append
endpoint paths to the trimmed base (`pkg/trcli/harness.go:436-441,481-494`).

Before any command applies or changes a tool's key mode, it must present:

1. **Principal** — the *origin* of the effective credential, never its value:
   `environment:YABANIN_API_KEY`; or the credential-store kind and the entry
   name (`default`); or, in session mode, `cached session key` or `new
   session key` followed by the *current* lookup origin. For a cached key
   that origin is not the verified minting parent: nothing in the cache
   records one (`pkg/trcli/session.go:200-205`), so the preview must label
   it as unverified. A stored `key_ref` is a
   reference, not proof of which credential the helper will return, and must
   not be presented as the effective one. When `YABANIN_API_KEY` is set and a
   stored `default` credential also exists, the preview must name the
   environment as effective and refuse to apply without an explicit
   confirmation, or show a non-secret fingerprint of each.
2. **Billing owner** — the account the gateway bills. **Undetermined**: no
   gateway response names it. `GET /v1/models` carries per model `id`,
   `object`, `created` and `owned_by`, and no account identity
   (`pkg/gateway/models_endpoint.go:258-285`); the harness keeps only the
   ids (`pkg/trcli/harness.go:436-466`). The session-key mint returns
   `id`, `key`, `expires_at`, `labels` and `dropped`
   (`pkg/gateway/sessionkeys_api.go:166-169`); `GET /v1/yabanin/usage`
   returns aggregates with no account identity
   (`pkg/gateway/sessionkeys_api.go:327-337`). The preview must print
   "undetermined" until an authenticated gateway identity response exists,
   which is an owner and architecture decision. As a ledger-side check,
   `GET /v1/yabanin/usage` is scoped to the calling key
   (`pkg/gateway/sessionkeys_api.go:419-437`) and is refused for session keys
   (`pkg/gateway/sessionkeys_api.go:401-405`).
3. **Server endpoint** — the effective gateway base URL, resolved as above.
   In session mode the preview must also name the target the session key
   helper resolves — `YABANIN_GATEWAY_URL` when set, else the stored URL —
   because the helper does not consult the flag
   (`pkg/trcli/session_harness.go:54-58`). The preview must compare the two
   *effective* targets, each after its own normalization, not the raw
   strings (`pkg/clientconfig/render.go:10-16`,
   `pkg/trcli/session.go:54-58`). When they resolve to different
   destinations, it must name the divergence and refuse to apply without
   an explicit confirmation.
4. **Observable capabilities** — what the *effective* credential can use.
    Today's probes authenticate as the parent credential. The models probe
    (`fetchModels`, `pkg/trcli/harness.go:436-466`) reads model ids; the
    endpoint probe (`probeTools`, `pkg/trcli/harness.go:468-506`) posts an
    empty `{}` and rejects only a 401 answer, or a 404 without `--force`
    (`pkg/trcli/harness.go:498-503`). Neither establishes what a session key
    can do: mint permission is checked only at mint time
    (`pkg/gateway/sessionkeys_api.go:78-82`), and the model list says
    nothing about endpoint capability. By source a session key resolves
    to its parent's key and organization (`pkg/auth/resolver.go:402`), so its
    model list should equal the parent's; that is unverified on an installed
    client.

**Verifying the two unresolved facts.** Billing owner: send one request with
the effective credential, then read `GET /v1/yabanin/usage` with the parent
credential and check that the request count for that key moved. Capabilities:
in a throwaway organization, list `GET /v1/models` and probe the tool
endpoint once with the parent credential and once with a minted session key,
then diff the two results. Until those runs exist, the capability line is a
parent-credential observation and the owner line stays "undetermined". Usage
counts are attribution evidence for the key, not billing-owner identity: run
the checks in a labelled, isolated organization over a bounded window, and
keep a separate billing-owner oracle.

**Proposed, not shipped:** a mode change would use the same journal, lock,
plan/diff, confirmation and rollback machinery as `connect` and `disconnect`;
the mode would be recorded alongside file changes so disconnect could revert
both. The proposed mode command's `--dry-run` would print the four presentation
facts and planned config/journal changes without writing. This differs from the
existing `connect --dry-run`, which prints the planned file diff and warnings
but still contacts the gateway (see the table above). No mode journal
transaction or mode command currently exists.

Command names are proposed until source review:

| Command (proposed) | Effect |
| --- | --- |
| `yb harness mode <tool>` | Print the current mode, principal origin, billing owner, endpoint and capabilities |
| `yb harness mode <tool> parent\|session [--ttl 8h]` | Preview the migration, confirm, then apply through the journal; `--dry-run` prints the preview only |

Current state: `--session` on `connect` is the only mode input
(`pkg/trcli/harness.go:103-104`); the mode is stored in `~/.yabanin/config.json`
under `harness.<tool>.session` (`pkg/trcli/session_harness.go:13-25`,
`pkg/trcli/login.go:223-232`) and is not part of the harness journal, so
`disconnect` leaves it set (`pkg/trcli/harness.go:200-218`); `connect`
prints warnings and diffs but not the four presentation facts; and no
mode-switch command exists (`pkg/trcli/harness.go:25-32`).

### Residuals and follow-up proposals

| Area | What exists | Residual |
| --- | --- | --- |
| Apply and rollback | `Engine.Apply`, `Engine.Rollback` (`pkg/harness/engine.go:108-143`, `pkg/harness/engine.go:236-321`), `runHarnessConnect` (`pkg/trcli/harness.go:160-175`) | The session mode lives outside the journal; `disconnect` does not revert it. Proposal below. |
| Doctor | `runHarnessDoctor` (`pkg/trcli/harness.go:268-315`) | Needs the parent credential to report and to probe. Proposal below. |
| Session minting | `harnessKey` (`pkg/trcli/session_harness.go:27-83`) | Falls back to the parent credential on five failure paths. Proposal below. |
| Mode switching | `harnessCmd` (`pkg/trcli/harness.go:25-32`), `harnessConnectCmd` (`pkg/trcli/harness.go:85-106`) | No mode command, no presentation facts. Proposal below. |

Each residual marked *proposal below* has one proposal with its success
example, two failure cases and an independent oracle.

### Proposal: record the key mode in the harness transaction

**Bound.** `Engine.Apply` (`pkg/harness/engine.go:108-143`) and
`Engine.Rollback` (`pkg/harness/engine.go:236-321`), driven by
`runHarnessConnect` (`pkg/trcli/harness.go:160-175`) and `disconnect`
(`pkg/trcli/harness.go:179-225`). The session mode is written separately by
`saveHarnessSession` (`pkg/trcli/session_harness.go:13-25`).

**Proposal.** Record the mode in the tool's harness transaction so that
`disconnect` reverts the files and the mode together.

- **Success example.** From a recorded prior mode and config,
  `connect codex --session`, then `disconnect codex`:
  `~/.codex/config.toml` is byte-identical to its pre-connect content, the
  journal shows the transaction `rolled_back`, and `config.json` is byte-
  identical to its recorded prior state, with `harness.codex.session` unset
  before the test.
- **Failure case 1.** A file edited by hand between plan and apply: `Apply`
  refuses with "file changed since planning" and commits no journal
  transaction. If a conflict occurs on a later file, backups from earlier
  files can remain; restoration is best effort and a failed restore is ignored
  (`pkg/harness/engine.go:119-142,179-213`).
- **Failure case 2.** A file edited by hand outside every managed block
  before rollback: only the managed blocks are removed, the hand edit
  survives, and the file reports `unapplied`
  (`pkg/harness/engine.go:288-305`, `pkg/harness/textblock.go:12-41`).
  `TestSurgicalRollbackKeepsUserLines` pins exactly this case, with its
  hand-edited line appended after the block
  (`pkg/harness/engine_test.go:71-103`). An edit made *inside* a managed
  block is removed with that block; `unapplied` only says that the unapply
  step rewrote the file. Do not rely on `disconnect` to keep an edit made
  inside a managed block.
- **Independent oracle.** SHA-256 hashes of the tool config taken by the
  test before and after, the journal file read directly from
  `~/.yabanin/harness`, and `config.json` read directly. None of them is
  `yb`'s own status output.

### Proposal: a doctor that reads no parent secret, and a fail-closed mint

**Bound.** `runHarnessDoctor` (`pkg/trcli/harness.go:268-315`), which needs
the parent credential to report (`pkg/trcli/harness.go:278-281`) and to
probe (`pkg/trcli/harness.go:289-291`); and the fallback paths of
`harnessKey` (`pkg/trcli/session_harness.go:46-78`,
`pkg/trcli/session_harness.go:85-88`).

**Proposal.** A doctor that reads no parent secret and checks config,
endpoint and mode consistency; and a session mode that fails closed when the
mint fails, with the parent fallback only behind an explicit flag.

- **Success example.** Session mode, mint endpoint unreachable: `yb harness
  key --tool codex` exits non-zero and prints nothing on stdout; the parent
  credential appears in no output.
- **Failure case 1.** A cached `ybs_` key exists for the same tool, exact
  resolved gateway string and encoded label set, with expiry more than ten
  minutes away: it is returned and no mint request is made; the recipient count stays zero
  (`pkg/trcli/session_harness.go:62-64`, `pkg/trcli/session.go:207-229`).
- **Failure case 2.** The parent key cannot mint (403
  `session_mint_not_allowed`, `pkg/gateway/sessionkeys_api.go:78-82`): the
  helper fails closed and never prints the parent credential.
- **Independent oracle.** The recipient's request log for
  `/v1/yabanin/session-keys`, a capture of the helper's stdout and stderr,
  and a canary parent key searched for in every output. Which credential an
  installed Codex actually sends is **undetermined**; a version-bound check
  of the installed binary's `auth.command` handling would settle it.

### Proposal: a mode command with a preview

**Bound.** `harnessCmd` (`pkg/trcli/harness.go:25-32`),
`harnessConnectCmd` (`pkg/trcli/harness.go:85-106`), the dry-run return
(`pkg/trcli/harness.go:150-153`), `confirmApply`
(`pkg/trcli/harness.go:540-557`) and `lookupAPIKey`
(`pkg/trcli/harness.go:559-575`).

**Proposal.** A mode command that previews the four presentation facts bound
to the effective credential and target, then applies through the journal.

- **Success example.** `yb harness mode codex session --dry-run` prints the
  principal origin, the billing owner as "undetermined", the effective base
  URL and the model ids. Hashes and mtimes of `~/.codex/config.toml`,
  `config.json`, the journal directory and the session cache directory are
  unchanged.
- **Failure case 1.** `YABANIN_API_KEY` is set and a different stored
  `default` credential exists: the preview names the environment as
  effective and does not apply without the explicit confirmation.
- **Failure case 2.** A non-TTY without `--yes`: nothing is applied
  (`pkg/trcli/harness.go:540-545`).
- **Independent oracle.** File hashes and directory listings captured by the
  test, and a recipient log of the gateway calls whose bearer values are
  compared by fingerprint, never in plaintext.
- **Undetermined.** Client upgrade: whether a newer Codex still honours the
  rendered `env_key` and `auth.command` block
  (`pkg/clientconfig/codex.go:29-51`) needs a version-bound check of the
  installed binary.

## Adding support for another tool

To contribute a new client adapter (render-only `yb client-config` output,
auto-edit harness support, or a documented refusal entry with a reason), or
to understand why the render and auto-edit tool lists differ, follow
[extensions/adapters.md](extensions/adapters.md) — the walkthrough pins the
`adapters.Adapter` contract, the managed-block rules and the compatibility
table to code.
