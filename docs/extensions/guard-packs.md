# Author a guard detector pack

A guard pack is a manifest plus declarative regular-expression detectors loaded
by `pkg/guardhooks`. It does not add Go code or a pipeline step. The public core
supports user-authored packs and signature verification; pack verification is
not a purchase or entitlement check. Distribution of your pack still requires
appropriate rights to its contents.

## Create a synthetic pack

The current loader expects exactly one `detector.json` payload per manifest.
The directory layout is:

```text
PACK_ROOT/
  example.marker/
    manifest.json
    detector.json
```

Keep `manifest.json` (up to 1 MiB) and `detector.json` (up to 4 MiB)
as regular files inside the pack directory. Links outside the directory
and named pipes are rejected. The manifest ID must match the directory.
A durable ID cannot contain `@` or a comma. The ID `core.guardrails`
is reserved. Versions may contain `@` but cannot contain a comma.
These characters delimit entries in the saved list of `id@version` pairs.

Run the following in a shell with Python 3. It writes a local example,
computes the digest of the exact payload bytes and sets `PACK_ROOT`.

```bash
PACK_ROOT="$(mktemp -d)"
python3 - "$PACK_ROOT" <<'PYTHON'
import hashlib
import json
import sys
from pathlib import Path

pack = Path(sys.argv[1]) / "example.marker"
pack.mkdir()
detector = {"detectors": [{
    "rule_id": "demo-marker",
    "rule_version": "1",
    "category": "secret",
    "pattern": "SYNTHETIC_MARKER_[A-Z]+",
}]}
payload = (json.dumps(detector, indent=2) + "\n").encode()
(pack / "detector.json").write_bytes(payload)
manifest = {
    "schema_version": "guardpacks.v1",
    "pack_id": "example.marker",
    "pack_version": "0.1.0",
    "runtime_api": "guardrails.v1",
    "files": [{"path": "detector.json", "sha256": hashlib.sha256(payload).hexdigest()}],
}
(pack / "manifest.json").write_text(json.dumps(manifest, indent=2) + "\n")
print(pack)
PYTHON
```

This command only writes example files; it does not activate a guard. The
pattern matches `SYNTHETIC_MARKER_TEST` and should not match `ordinary text`.
It is a demonstration marker, not a useful production secret detector.

The data shapes are `PackManifest` in `pkg/guardhooks/pack.go` and
`DetectorPackFile` / `RegexDetectorSpec` in `pkg/guardhooks/lifecycle.go`.
Each detector has a rule ID, rule version, category, and a pattern
using Go regular-expression syntax. Test realistic positive, negative, and
boundary inputs before relying on a detector's decisions.

## Experimental weighted digit rules

Opt in by setting `schema_version` to `guardpacks.v2-preview.1` and keeping
`runtime_api` at `guardrails.v1`. The preview uses `rules` instead of `detectors` in
`detector.json`. Every rule requires `weighted_digits`. Never put
`weighted_digits` in a `guardpacks.v1` pack. A v1 reader can ignore unknown
detector fields and run the regex alone.

This synthetic inventory rule matches `12340` but not the decoy `12341`,
even though both pass the regex and the first check.

```json
{
  "rules": [
    {
      "rule_id": "inventory",
      "rule_version": "1",
      "category": "secret",
      "pattern": "\\b[0-9]{5}\\b",
      "weighted_digits": [
        {"weights": [2, 2, 3], "modulus": 11, "remainder": 10},
        {"weights": [3, 1, 7, 9], "modulus": 13, "remainder": 10}
      ]
    }
  ]
}
```

Use the exact pattern `\b[0-9]{N}\b` with the total digit count in place of
`N`. The word boundaries use Go's ASCII definition. Adjacent ASCII letters,
digits and underscores prevent a match. Each step multiplies the
preceding digits by its weights in order, sums the products, then takes
the result modulo `modulus` and again modulo `remainder`. The result must
equal the next digit. The first step sets the initial prefix length, and
each later step adds one weight to include the previous check digit.
The match must have exactly the prefix length plus the number of steps, and
all steps must pass.

- Use 1 to 4 steps, a nonempty prefix, and at most 64 digits total.
  Each step needs integer weights from 0 to 255 with at least one nonzero
  weight, a `modulus` from 2 to 65,535, and a `remainder` from 2 to 10.
- Use 1 to 256 rules with unique rule IDs and categories that support span
  redaction. `credential` is not allowed. Pack and rule IDs and versions
  must be 1 to 128 characters from `A-Z`, `a-z`, `0-9`, `_`, `.`, and `-`.
  Pack IDs must also be local directory names. `core.guardrails` is reserved.
  Preview field names are case-sensitive. Unknown or duplicate fields and
  `null` are rejected.
- More than 10,000 regex candidates for one rule in an evaluation causes
  a detector error even if none would pass the digit checks. An evaluator
  with a weighted rule also rejects more than 10,000 total findings,
  including findings from earlier rules. It returns no partial results.

Update the manifest's `files` entry with the SHA-256 of the exact
`detector.json` bytes. Signed packs still use `guardpack-sig.v1` with
Ed25519 and are rejected without a configured verifier. Changing the
schema or file digest requires a new signature.

Readers without preview support reject the schema before loading the
payload. Confirm every pack reader supports it before activation, and
simulate both the match and the decoy first.
Failed staging leaves the active chain untouched. Keep the previous verified
artifacts for rollback. Before downgrading, restore a compatible selection
through the existing lifecycle and verify the saved state, replica loads,
and startup configuration. Do not relabel a preview artifact as v1 or rely
on a preview predecessor as a rollback target after downgrading.

## Reviewed INN-12 replacement

An additive pack leaves the built-in detectors in place. Use
`guardpacks.v2-preview.2` for a signed replacement. Only `ru` with one
weighted rule named `inn12` is eligible. The rule must have
`"replaces_builtin": "ru:inn12"`, category `innsnils` and a whole-word
12-digit pattern. Both the dedicated INN-12 detector and the 12-digit
branch of the combined INN detector yield to this rule. INN-10 and SNILS
stay enabled. The [previous](../../pkg/guardhooks/testdata/replacement/ru/versions/1/detector.json)
and [revised](../../pkg/guardhooks/testdata/replacement/ru/versions/2/detector.json)
test inputs illustrate different check digits. They contain no signer
keys and are not installed automatically.

1. Review both signed versions offline. Compare their results on the
   same synthetic input using [yb evaluate pack](../../pkg/guardhooks/pack_doc.md#preview-a-signed-transfer).
   Obtain the trusted public key and expected canonical SHA-256 values
   independently of the pack directory.
2. Configure the public key on admin and every gateway replica. Set
   `YABANIN_GUARD_PACK_REPLACEMENT_DIGESTS` on those processes to a
   comma-separated list of approved canonical digests, including the
   rollback version. Each entry is 64 lowercase hexadecimal characters.
   Omit spaces and duplicates. Invalid settings fail verifier setup.
   The signed file's `manifest_sha256` cannot authorize a replacement.
3. Install both versions on every replica before activation. In the
   inventory, validate and simulate the intended row. Validate the
   previous version as well. Activation checks the exact manifest bytes
   reviewed and the current durable revision. Approval alone does not
   change the selection.
4. Verify actual masking or denial, then repeat after restart. Keep the
   previous signed files and approvals through rollback. A server missing
   an approval cannot stage or restore that replacement. Requests already
   admitted keep their guard selection until they finish.

## Install multiple revisions

Keep each pair of files together.

```text
PACK_ROOT/
  ru/
    versions/
      1/
        manifest.json
        detector.json
      2/
        manifest.json
        detector.json
```

For admin actions, send `pack_id` and `version` separately. The inventory
field `dir` identifies a row, for example `ru/versions/2`. Explicit selection
and durable recovery prefer an exact nested directory. An unreadable,
linked or malformed revision blocks that selection. With no such directory,
the flat pair under `ru/` remains eligible only for its declared version.
Choose simple directory names without separators or surrounding spaces.
Keep old path-shaped versions in the flat layout.

Startup by pack ID from the environment still uses the flat files.
Avoid two different copies of the same revision. A saved hash mismatch
prevents recovery. The inventory admits up to 256 entries at the root and
256 more across all version directories, including stray entries.
Exceeding either limit fails the listing.

## Verify and stage before activation

`LoadDetectorPack` verifies an unsigned pack and compiles its detectors;
`LoadDetectorPackWithVerifier` additionally accepts the configured signature
verifier. `PackLifecycle.Stage` keeps a candidate separate from the active
hook. Successful staging is not activation.

The loader checks schema/runtime versions, identity, file digests, supported
payload shape, detector definitions, and regular-expression compilation. Current
limits include a 1 MiB manifest, a 4 MiB detector file, and 256 detectors per
pack. Path checks constrain reads to the resolved pack root. After changing a
payload, regenerate its digest; a stale digest must fail verification.

An operator configures the local pack root through `YABANIN_GUARD_PACK_DIR`.
`YABANIN_GUARD_ACTIVE_PACKS` supplies startup pack IDs. The guard behavior is
controlled separately by `YABANIN_GUARD_MODE` (`off`, `log`, `redact`, or `deny`).
Copy or mount the pack into the operator-configured paths for the processes
that need to load it; the gateway does not download the example from your
shell's temporary directory. The standard quickstart does not configure these
pack mounts or the lifecycle for you.

### Choose the startup source

Set `YABANIN_GUARD_PACK_STARTUP` on every gateway replica. Change it by
restarting the gateway. A blank value selects `database`. Surrounding
whitespace and case are ignored. Other values prevent startup.

| Value | With a database | Without a database |
| --- | --- | --- |
| `database` (default) | Restore the saved selection, including older records and rollbacks to built-in hooks. Use the environment IDs only when there is no record. | Load the environment IDs. |
| `env` | Reapply the environment IDs through the revision check on each start. This can replace an activation or rollback made by an administrator. | Load the environment IDs. |

Use the same mode and bootstrap IDs on every replica. In `env` mode, a
successful change updates the shared record for the other replicas.
Restarting with the same selection leaves its revision unchanged.
Both modes check the integrity of the selection. A changed manifest
cannot silently replace a pinned version. An older record without a digest
can only identify the pack by ID and version.

Set `YABANIN_GUARD_PACK_DIR` and mount the selected files on every replica
before using the activation API. A gateway without a root does not watch
later activations. If guards are enabled and the database already selects
an external pack, omitting the root prevents startup in either mode.
A gateway with guards off and no pack root needs no policy database.

An unreadable saved pack prevents startup in `database` mode. In `env`
mode an inaccessible root with a stored record also prevents startup.
Without a stored record, an inaccessible configured root logs a warning
and keeps the built-in hooks. An empty list when environment IDs are
needed or a broken requested pack in an accessible root prevents startup.

`YABANIN_GUARD_PACK_MODE=shadow` puts loaded packs in log mode. An empty
value uses the gateway guard mode. Other values are rejected. Built-in
hooks keep the gateway guard mode when no pack is active.

## Admin lifecycle API

The admin routes require root-admin authorization and the configured lifecycle.
They are not gateway bearer-key endpoints. An unwired lifecycle returns **503**.
Use the admin UI or the deployment's authenticated admin API flow, including
its session and CSRF requirements; do not substitute a gateway API key.

| Route | Purpose |
| --- | --- |
| `GET /api/guard-packs` | Discover packs under the configured local root |
| `GET /api/guard-packs/status` | Inspect durable and runtime state |
| `POST /api/guard-packs/validate` | Validate the requested pack |
| `POST /api/guard-packs/compare-coverage` | Compare signed declarations for two versions |
| `POST /api/guard-packs/compare-sample` | Compare matches from those two detector sets on the same sample |
| `POST /api/guard-packs/simulate` | Evaluate sample text without activation |
| `POST /api/guard-packs/activate` | Stage and activate a pack through the durable policy store |
| `POST /api/guard-packs/rollback` | Attempt to restore the previous active version |

Validation and activation identify the pack with **`pack_id`**, not `id`:

```json
{"pack_id":"example.marker","version":"0.1.0"}
```

A simulation request additionally supplies `sample`:

```json
{"pack_id":"example.marker","version":"0.1.0","sample":"SYNTHETIC_MARKER_TEST"}
```

The pack directory must match the manifest ID. Both validation and simulation
return `manifest_sha256` for the exact manifest bytes, including any signature.
The separate `digest` covers the canonical payload and omits the signature.

For a verified signature, validation also returns `signed_coverage`. Expand
the verified result in the dashboard to review eight publisher declarations.
An omitted scenario is `unknown`. Explicit `partial` and `not_covered` entries
include a signed reason. The inventory's `coverage` field is a declaration
read from disk before the detectors have been checked. Unsigned packs have
no `signed_coverage` field.

For offline review, supply the trusted key and the approved payload digest
from an independent channel. The JSON matches the nested validation result.

```bash
yb evaluate pack --manifest current/manifest.json --coverage \
  --trusted-key "publisher=$PUBLIC_KEY" --expected-digest "$CURRENT_SHA256"
```

To compare two signed versions of the same pack offline, use distinct
approved payload digests. For `--compare-coverage` or `--compare-sample`,
supply `--previous-trusted-key` when the earlier version used a different
signing key. Omit it to verify both versions with the current key.

```bash
yb evaluate pack --compare-coverage --manifest current/manifest.json \
  --trusted-key "publisher=$PUBLIC_KEY" --expected-digest "$CURRENT_SHA256" \
  --previous-manifest previous/manifest.json \
  --expected-previous-digest "$PREVIOUS_SHA256" \
  --previous-trusted-key "earlier-publisher=$PREVIOUS_PUBLIC_KEY"
```

The JSON includes a coverage report for each of `current` and `previous`.
`changed_scenarios` lists EV-A01 through EV-A08 in order when a state
or signed reason differs. Identical declarations yield `[]`, even after
key rotation. The command reads no sample and leaves both versions
untouched. To check what each version detects on a synthetic example,
replace `--compare-coverage` with `--compare-sample` in that command and
redirect the input from a private file with `< synthetic.txt`. Keep both
digests and keys. The command verifies the pair before reading stdin and
returns the same report as the admin sample comparison below. Use one
mode per invocation. The older text preview still expects one publisher
key for both versions.

In the dashboard, validate two signed versions of the same pack. Select
which is current and which is previous. Compare the declarations before
sending a sample. To run the same check with a root session and CSRF token,
send `POST /api/guard-packs/compare-coverage` with `pack_id` and two objects
named `current` and `previous`. Each needs `version`, `manifest_sha256`,
`digest` and the verified `key_id`. Use the exact validation results.
If either version changes on disk, validate it again before comparing.

For a second, independent check, enter a synthetic example in the
comparison panel. The panel has its own field and clears it on submission.
The single-version simulation draft stays separate. The comparison runs
only the two requested detector sets. It makes no activation decision and
does not exercise the rest of the gateway policy.

To reproduce it with the admin API, send the same two selections to
`POST /api/guard-packs/compare-sample` with one extra top-level field,
`sample`. Use 1 to 16,384 UTF-8 bytes with no NUL. Whitespace matters.
With both versions verified, each of `current` and `previous` identifies
its pack, version, signing key and payload digest. Each side also includes
`matches` in evaluator order and `at_finding_limit`. Each match gives the
rule ID, rule version and half-open byte range in the original sample.
For example, in `Ω ALPHA_8 BETA_1`, `BETA_1` occupies bytes [11, 17).

`matches_changed` compares these ordered matches, including rule versions.
At 10,000 findings on either side, `comparison_at_limit` is true. Results
at the limit cannot establish that the complete match sets are identical.
Use a smaller input for another check. A failed comparison returns no
partial report. Review the selected versions again before retrying.

To activate the reviewed manifest, copy `manifest_sha256` into the optional
`expected_manifest_sha256` string on the activation request. Use 64 lowercase
hex characters. The dashboard requires a successful validation and always
sends this value. A changed manifest, even a formatting change, returns 409
before staging. Repeat validation and review the new hash. Existing clients
omitting the field retain the previous version-only request behavior.

With migration 0040 each activation stores a revision and the SHA-256 of
the exact manifest. The manifest binds the detector file. A set of packs
uses one hash over the individual manifest hashes in pack ID order.
Each pack ID must be unique. A replica with different bytes keeps its last working rules and retries. A cold start
with a mismatched selection fails. Restore the reviewed files, or publish
changed content under a new version and activate it explicitly.

Revision zero denotes an old selection without a recorded hash. Review and
activate a new version to pin it. Rollback cannot promote an unpinned
predecessor, even on the first start after migration. Review and explicitly
activate those files if needed. Upgrade all readers before relying on this
check. Before removing migration 0040, return to the built-in chain.
Downgrading discards revision and rollback hashes.

GET `/api/guard-packs/status` reports the requested `revision` and any
stored `active_manifest_sha256` and `previous_manifest_sha256`. The local
load check fails if the active files differ from the saved proof, even
when the replacement carries the same name and version.

### Pin the deployment state before a change

On activation or rollback, set the optional JSON field `expected_revision`
to the `revision` you reviewed in `GET /api/guard-packs/status`. The revision
guards against intervening deployment changes. `expected_manifest_sha256`
guards against changes to the candidate's manifest bytes. Activation can use
both checks in the same request.

`expected_revision` must be a nonnegative 64-bit integer. Both routes return
**400** for extra fields, duplicate JSON keys, or an invalid revision such as
`null`, a negative number, or a value outside the signed 64-bit range. Omitting
the revision preserves legacy behavior. Rollback still accepts no body or `{}`.

For example, after reviewing the active and previous versions at revision 42,
send `{"expected_revision":42}` to `POST /api/guard-packs/rollback`. If another
operator changes the selection and then restores the same active version,
revision 42 is still stale. The request returns **409** without writing pack
state. Read status again and review both versions
before submitting a new request pinned to the freshly reviewed revision. A
replica that lost the compare-and-swap can handle that new pinned request
without a restart.

The durable compare-and-swap must succeed before a change is published locally.
A policy-store failure is not a successful change. Check replica metrics and
logs as well as durable status; a committed version alone does not prove every
replica has loaded its files.

Rollback is conditional: it needs a restorable prior state, pack contents where
required, and a successful durable update. It can fail when the previous pack
is unavailable, when no prior version exists, or when a concurrent activation
wins. Preserve the previous artifacts and test restoration before rollout.
Removing an environment variable is not a general substitute for updating
already-persisted active state.

## Signatures and detection limits

Unsigned v1 and preview.1 local packs are accepted even with verifier keys.
Preview.2 requires a signature and explicit digest approval for activation.
Configuring keys does **not** enforce a signed-only pack policy. A manifest
that declares a signature must pass verification; without a verifier it is
rejected, and an unsupported scheme or algorithm is also rejected.

The supported envelope uses `guardpack-sig.v1` and Ed25519 over the canonical
pack payload. Trusted keys come from `YABANIN_GUARD_PACK_VERIFY_KEYS_DIR` or
`YABANIN_GUARD_PACK_VERIFY_KEYS` (`key-id=base64` entries). Read
`pkg/guardhooks/packsign.go` for key parsing and canonical verification rather
than signing a differently serialized manifest by guesswork.

Checksums alone do not authenticate an author. A valid signature associates
the payload with a trusted key; it does not prove detector effectiveness,
policy suitability, or complete coverage. The current declarative loader
compiles regex data and does not execute arbitrary pack code. It still adds
per-request work and can cause false positives or missed detections. Validate
those effects in log/shadow scenarios before enabling blocking or redaction.

See [extension boundaries](README.md), [policy steps](pipeline-steps.md), and
[offline evaluation](../evaluation.md). The built-in `yb evaluate guards`
workflow is not automatically an evaluation of your newly authored pack;
exercise the pack-specific loader/simulation path as well.
