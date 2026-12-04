# `yb harness`

`yb harness` connects a local client tool to the gateway without writing the
API key into the tool's config.

| Command | Effect |
| --- | --- |
| `yb harness list` | Tool, support, install, config path, connected or drift |
| `yb harness connect <tool>` | Plan, diff, then apply. `--yes` skips the prompt. A non-TTY without `--yes` changes nothing. `--dry-run` prints the planned file diff and writes nothing |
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
`yb harness key --tool <tool>` mints a `ybs_` key whose labels are the
profile's static labels, the git checkout of the helper's working directory,
and `.yabanin.yml`. The key is cached under `~/.yabanin/sessions` (`0700`,
files `0600`) until ten minutes before it expires. A mint failure prints the
parent key and a warning on stderr so the tool keeps working. `yb logout`
deletes the session cache. If `yb ci finish` does not run, the key dies at
its TTL.

Claude Code caches the helper for five minutes
(`CLAUDE_CODE_API_KEY_HELPER_TTL_MS`). Codex refreshes on
`refresh_interval_ms` (five minutes). A branch change is therefore visible
only after that delay. The labels are computed in the helper process's
working directory. A check against the installed Claude Code and Codex
helpers was not run in this change; the cache key includes the encoded
label set, so a different branch produces a different file.

## Key modes and mode migration (proposed contract)

A tool helper resolves one of two key modes:

- **parent mode** (the default) — the helper returns the profile's stored API key.
- **session mode** — the helper mints a scoped `ybs_` session key with the
  tool's TTL and label set, as described under "Session keys".

Before any command applies or changes a tool's key mode, it must present:

1. **Principal** — the profile name and credential-store reference that will
   supply the key.
2. **Billing owner** — the account the gateway bills for requests under it.
3. **Server endpoint** — the effective gateway base URL after flag,
   `YABANIN_GATEWAY_URL` and stored-profile resolution.
4. **Observable capabilities** — the model list the gateway serves at
   `/v1/models`.

A mode change goes through the same journal, lock, plan/diff, confirmation and
rollback machinery as `connect` and `disconnect`; there is no second launcher
or state file. The migration is recorded in the tool's harness transaction
alongside its file changes, so `disconnect` reverts both the files and the
mode. The mode command's `--dry-run` prints the four presentation facts and
the planned config and journal changes, and writes nothing. It is a
different flag from the existing `connect --dry-run`, which prints only the
planned file diff and warnings.

Command names are proposed until source review:

| Command (proposed) | Effect |
| --- | --- |
| `yb harness mode <tool>` | Print the current mode, principal, billing owner, endpoint and capabilities |
| `yb harness mode <tool> parent\|session [--ttl 8h]` | Preview the migration, confirm, then apply through the journal; `--dry-run` prints the preview only |

Current state: `--session` on `connect` is the only mode input; the mode is
stored in `~/.yabanin/config.json` and is not yet part of the harness journal,
so `disconnect` leaves it set; `connect` prints warnings and diffs but not the
four presentation facts above (the billing owner has no gateway response field
yet); and no mode-switch command exists. Refusing to fall back to the parent
key when a session-key mint fails, and a doctor that does not need the parent
key, are separate follow-up contracts.

## Adding support for another tool

To contribute a new client adapter (render-only `yb client-config` output,
auto-edit harness support, or a documented refusal entry with a reason), or
to understand why the render and auto-edit tool lists differ, follow
[extensions/adapters.md](extensions/adapters.md) — the walkthrough pins the
`adapters.Adapter` contract, the managed-block rules and the compatibility
table to code.
