---
title: Vertical chat profiles
description: Preview education and legal rules offline, then enable a verified revision for a specific organization.
---

# Vertical chat profiles

The gateway loads two external chat profiles when it starts with a database.
Neither runs on requests until you assign a revision to an organization.

| Profile | Region | Effect of the shipped version 1 |
| --- | --- | --- |
| `education_ferpa` | `US` | A match on `student`, `grade` or `gpa` adds the internal flags `ferpa_flagged` and `education_data_detected`. The original text can reach the provider. |
| `legal_privilege` | `GLOBAL` | A match on `attorney-client`, `privileged communication`, `work product doctrine` or `confidential legal advice` stops the chat request with HTTP 403 before dispatch. |

The gateway uses the text of the **last message**. Legal appends a space
and the first system message. Matching lowercases the text and uses the
first matching literal in file order. Even `upgrade` contains `grade`.
Earlier turns, other transports and separate requests are outside this
check. These rules provide neither automatic redaction nor a determination
of legal compliance. Configure [residency](residency-packs.md) separately.

## Install and verify

Verify your release and its `SHA256SUMS` before installing it. Keep
`packs/verticals` and `packs/residency` beside the gateway executable.
The gateway images include both directories. To relocate only the vertical
files, set `YABANIN_VERTICAL_ASSETS` to the absolute directory containing
both JSON files. The shipped SHA-256 values still apply.

| File | SHA-256 of the shipped bytes |
| --- | --- |
| `education_ferpa.json` | `67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612` |
| `legal_privilege.json` | `3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424` |

Missing, modified or invalid required files stop startup even without
assignments. A gateway without a database needs no vertical files and
rejects explicit profile selections and assignments.

## Preview a decision

Run the following from the installation root with `yb` on your path.
Use synthetic text. The command reads one UTF-8 JSON object of at most
16,384 bytes from standard input. Supply a nonempty string in `prompt`
and optionally a string in `system_prompt`. Duplicate and unknown fields
are invalid.

```bash
LEGAL_SHA=3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424
printf '%s\n' '{"prompt":"Draft note","system_prompt":"Attorney-client"}' |
  yb evaluate vertical --dir "$PWD/packs/verticals" \
    --pack-id legal_privilege --region GLOBAL --expected-digest "$LEGAL_SHA"
```

Expect `denied: true` and `metadata.privilege_term` equal to
`attorney-client`. Remove the system message to get `denied: false` and
empty metadata. Both decisions exit successfully. A failure to verify
the file or read the sample exits with an error. The command evaluates
the local transform only. It leaves gateway settings unchanged.

For a proposed revision, keep the existing file intact. Put the new
`legal_privilege.json` in a separate directory and set `NEXT_SHA` to its
independently approved digest. Change `pack_version` whenever bytes change.
The comparison rejects two different digests with the same version.

```bash
printf '%s\n' '{"prompt":"Confidential legal advice"}' |
  yb evaluate vertical --dir "$PWD/proposed" \
    --pack-id legal_privilege --region GLOBAL --expected-digest "$NEXT_SHA" \
    --previous-dir "$PWD/packs/verticals" --expected-previous-digest "$LEGAL_SHA"
```

The top-level decision describes the proposal. Inspect `previous` for
the original result. A difference in denial, reason or metadata sets
`decision_changed` to true. A version change alone leaves it false.
The offline output can include a matched rule and its configured reason.
The gateway returns a generic permission error on denial.

## Enable a revision

The examples below replace the **entire list**. They assume an empty
configuration. On a shared server, preserve all other entries in both
lists and update only the intended pairs.

For the shipped profile, set `ORG_ID` to the organization's canonical
lowercase UUID and use the verified `LEGAL_SHA` above.

```bash
export YABANIN_VERTICAL_ASSIGNMENTS="${ORG_ID:?}=legal_privilege@${LEGAL_SHA:?}"
```

Restart the gateway with this setting. The assignment must name the
verified revision. The gateway accepts up to 256 comma-separated entries
in evaluation order, with one entry per organization and profile pair.
There is no wildcard. Remove a pair and restart to disable that assignment.
An empty list disables both profiles for all organizations.

To select an approved replacement instead, configure both the directory
and its pins. Update all affected assignments together.

```bash
export YABANIN_VERTICAL_PACK_DIR="$PWD/proposed"
export YABANIN_VERTICAL_PACK_PINS="legal_privilege=${NEXT_SHA:?}"
export YABANIN_VERTICAL_ASSIGNMENTS="${ORG_ID:?}=legal_privilege@${NEXT_SHA:?}"
```

Use lowercase SHA-256 values. Separate multiple pins with commas.
Profiles without explicit pins still use the shipped files. Unknown profile IDs,
duplicate entries and stale assignments stop startup. The gateway checks
organization UUID syntax at startup. Confirm the target organization
exists and has the intended UUID before adding an assignment. The running gateway
keeps its snapshot until restart. To roll back, restore the previous
files, pins and assignments as one set and restart.

Check `gateway_vertical_chat_outcomes_total` for aggregate `annotated`
and `denied` outcomes. A request denied after an annotation counts once
as denied. The counter carries neither organization IDs nor matched terms.

## Go clients

The `education` and `legal` packages load shipped bytes in `New()` and on
first use of a zero-value pack. An unavailable revision denies evaluation
and transformation. Construct a new instance after restoring the files.
Use `Load(dir, digest)` for explicit error handling and an approved
replacement or `Load("", "")` for the shipped version. `Digest()` identifies
the loaded file. In-memory residency overrides leave that digest unchanged.
