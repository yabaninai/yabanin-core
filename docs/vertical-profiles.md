---
title: Vertical chat profiles
description: Install and verify vertical assets, preview shipped defaults, and assign verified education or legal chat profiles.
---

# Vertical chat profiles

A database-backed gateway loads seven external Apache-2.0 assets at startup.
Only education and legal are assignable to organization chat traffic, and
each runs on requests with an assignment. Carbon, defense, finance, halal and
healthcare register as library rows. Their plain Go adapters support direct
Go registries through `Register`, `EnableFor` and `PreTransform`.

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
`packs/verticals` and `packs/residency` beside the gateway executable. Both
gateway images and standalone distributions include all seven vertical assets.
To relocate the vertical files, set `YABANIN_VERTICAL_ASSETS` to the absolute
directory containing the shipped
JSON files; the shipped pins still apply. Unset it to use the executable-adjacent
directory. The gateway does not search the working directory.

| ID | File in `packs/verticals` | Region | Gateway scope | SHA-256 of the shipped bytes |
| --- | --- | --- | --- | --- |
| [`carbon_brsr`](verticals/carbon.md) | `carbon_brsr.json` | `GLOBAL` | Library preset | `2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012` |
| [`defense_itar`](verticals/defense.md) | `defense_itar.json` | `US` | Library preset | `b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29` |
| `education_ferpa` | `education_ferpa.json` | `US` | Assignable chat | `67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612` |
| [`finance_rbi`](verticals/finance.md) | `finance_rbi.json` | `IN` | Library preset | `08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f` |
| [`halal_bpjph`](verticals/halal.md) | `halal_bpjph.json` | `GLOBAL` | Library preset | `fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3` |
| [`healthcare_phi`](verticals/healthcare.md) | `healthcare_phi.json` | `GLOBAL` | Library preset | `82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767` |
| `legal_privilege` | `legal_privilege.json` | `GLOBAL` | Assignable chat | `3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424` |

Missing, modified or invalid selected files stop database-backed startup,
naming the failed pack ID, even without assignments. A gateway without a database
needs no vertical files and rejects explicit profile selections and assignments.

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
the file or read the sample exits with an error. For any of the seven files,
`--region` must match its profile region in the table; it is not a model
residency decision. A preview of shipped defaults runs the local transform
without live model, organization or gateway settings. It does not activate
the profile or emit the input or transformed prompt as output fields.
For education, use `--pack-id education_ferpa --region US` with its pin from
the table. A synthetic prompt containing `student` returns both education
flags with `denied: false`.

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

For education and legal, the top-level decision describes the proposal.
Inspect `previous` for the original result. A difference in denial, reason or
metadata sets `decision_changed` to true. A version change alone leaves it false.
The offline output can include a matched rule and its configured reason.
The gateway returns a generic permission error on denial. Comparisons involving
a library preset program return denial classification, finding counts and
prompt/model change flags instead of returning metadata or transformed content.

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

Use lowercase SHA-256 values. Separate multiple pins with commas. Each of the
seven assets is individually selectable by operator pin. A listed pin selects
that file from the override directory, and an unlisted ID uses its shipped
revision. A failed selected load stops database-backed startup and names the ID.
Only education and legal accept chat assignments. Unsupported profile IDs,
duplicate entries and stale assignments stop startup.
The gateway checks organization UUID syntax at startup. Confirm the target
organization exists and has the intended UUID before adding an assignment. The
running gateway keeps its snapshot until restart. To roll back, restore the
previous executable, files, pins and assignments as a matching set and restart.
To return an overridden chat profile to the shipped revision, remove its
override pin and update or remove its assignments before restarting. Unset the
override directory if no pins remain.

Check `gateway_vertical_chat_outcomes_total` for aggregate `annotated`
and `denied` outcomes. A request denied after an annotation counts once
as denied. The counter carries neither organization IDs nor matched terms.

## Go clients

Each of the seven Go packages provides `Load(dir, digest)` for explicit
installation with an absolute directory and a trusted lowercase SHA-256 pin.
`Load("", "")` verifies the shipped file using the same lookup as `New()`.
An explicit load does not use the gateway's override settings. Education and
legal also load on first use of a zero-value pack; initialize the other five
with `New` or `Load`. If verification fails, `Load` returns an error, and an
unavailable instance denies evaluation and transformation. Construct a new
instance after restoring the files. The education and legal adapters expose the
loaded pin through `Digest()`.

A call-level residency override takes precedence over instance rules set by
`SetRules`, which take precedence over the verified defaults. These overrides
do not change the file digest. Each instance holds its own runtime state:
recreating it or restarting the process resets rule overrides, defense pool
entries, finance allow-list entries and pending markers, and carbon factor and
budget changes. Rollback restores the selected files, not that runtime state.

## Program service declarations

`vertical.profile.v1` keeps its original marker and program v1 formats. For a
service declaration, set the nested `program.version` to `2`. Keep the local
program's `requires`, `evaluate`, `transform` and `report`. Add `services`
with 1–16 unique logical IDs. Each declaration is a capability requirement;
the installed major must fall between `min_major` and `max_major`, inclusive.
Core supplies `local_operators` and `cost_records` at major 1. `profile.Load`
grants neither `remote_lookup` nor `remote_evaluate`, so it refuses a service
program with `ErrCapability`. Inspection does not contact a service.
`profile.LoadForHost` admits a service program to a host that passes the
capabilities it discharges itself; `profile.LoadServiceProgram` is that load
with `remote_evaluate` at major 1.

Example `services` entry (synthetic schema pins):

```json
{
  "id": "example.scan", "capability": "remote_evaluate", "min_major": 1, "max_major": 2,
  "input": {"id": "input.v1", "sha256": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
  "output": {"id": "output.v1", "sha256": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
  "projection": {"field": "prompt", "wire": "text", "type": "string"},
  "channel": "chat_input_text", "deadline": "250ms",
  "request_byte_cap": 4096, "reply_byte_cap": 1024, "max_in_flight": 2,
  "max_cost": 0, "effect": "mandatory"
}
```

Only the string `prompt` may be projected. `wire` names one literal JSON member:
an ASCII letter followed by up to 63 ASCII letters, digits or underscores.
The deadline is a positive Go duration of at most 30 seconds. Each byte cap
is 1–1,048,576; `max_in_flight` is 1–64. `max_cost` is a required nonnegative
integer in micro-USD, including zero for no charge. `effect` is `mandatory` or
`advisory`; both require the declared capability. Destination, credential and
executable members are invalid.

At most one `transform.steps` entry may reference a declared service:
`{"op":"service_check","service_id":"example.scan"}`. A verified program's
`Services()` returns a copy of its declarations; `ServiceCheck()` returns the
selected ID or the empty string. A local transform cannot execute this check.
The step sees the text its earlier steps produced, and later steps run only
after it passes. Offline inspection, and a gateway without the startup file
described below, refuse the request at this step.

## Gateway service checks

A database-backed gateway discharges a program's `service_check` for
`POST /v1/chat/completions` when all three are configured:

- the organization holds an assignment for the profile
  ([enable a revision](#enable-a-revision));
- `YABANIN_PACK_SERVICES_FILE` names an absolute JSON file with a `bindings`
  array. Each binding connects one organization to one declared logical
  service: HTTPS origin and literal path, revision, schema pins,
  `credential_ref`, deadline, byte and in-flight caps, cost cap, processing
  and storage locations, evidence expiry, and an optional unit-price pin; and
- `YABANIN_PACK_SERVICE_CREDENTIALS_DIR` names an absolute directory holding
  one bearer token file per `credential_ref`. Rotation requires a restart.

A binding whose origin host is an IP literal — a loopback fixture, a private
or internal address — is refused unless its exact origin is listed in
`YABANIN_PACK_SERVICE_ALLOWED_ORIGINS`: comma-separated exact
`https://host[:port]` origins, checked again by the transport before every
dial. One entry admits one host and port only: never a wildcard, a path, a
redirect or another port of the same host. A DNS-name origin needs no entry,
and listing one changes nothing at the dial: a name's answer can rebind, so a
name that resolves to a private address is refused like any other name.
Changing the list requires a restart.

The gateway installs the whole snapshot at startup or refuses to start. A
binding without a matching verified declaration, one above the declaration's
ceilings, an IP-literal origin that is not allow-listed, a missing or malformed
credential, or several service checks for one organization each stop startup
and install nothing. Without the startup file nothing is installed.

A hop is paid from the operator unit price table that
`YABANIN_UNIT_PRICING_FILE` names: the binding's `price` pin selects the row by
provider and model and must carry the table's SHA-256 digest, and the table's
`date` must be a calendar day (`YYYY-MM-DD`) so the receipt can record it. The
gateway loads the table once at startup, logs its digest and as-of date, and
refuses to start on a missing, malformed or ambiguous file. A `date` in
another form is warned about instead: the gateway starts and audio and image
metering still price from the table, while a paid hop fails closed as
unpriced. Without a table, with a pin that names another one, or with such a
date, the hop stays unpriced and a mandatory
check answers `pack_service_unavailable` before anything is dispatched.

A check sends only the declared prompt text under the configured wire field.
A `mandatory` effect refuses the request before any model call or response
cache lookup, with a stable error `code`:

| `code` | HTTP | Cause |
| --- | --- | --- |
| `pack_service_match` | 403 | the validated reply reports a finding |
| `pack_service_invalid_reply` | 503 | no validated reply arrived |
| `pack_service_timeout` | 503 | the deadline passed |
| `pack_service_unavailable` | 503 | refused before dispatch, or no usable binding |
| `pack_service_unsupported` | 400 | streaming, tools or content parts |
| `pack_service_unsupported` | 503 | verified chat mode |

An `advisory` effect never decides the request. It adds the response header
`X-Yabanin-Service-Coverage` with `clean`, `degraded` or `unsupported`. A
mandatory assignment reports `clean` on a request it lets through. Streaming
requests, tool calls and content parts cannot be checked: an advisory
assignment reports `unsupported` and continues. A disabled binding and an
organization without a binding make no service call. Check outcomes count
toward `gateway_vertical_chat_outcomes_total` as `denied` or `annotated`.

The shipped education and legal adapters load marker-based profiles only. No
shipped assignable profile declares a service, so activation needs a
program-capable profile revision that this release does not ship.

## Operator-pinned service programs

`YABANIN_PACK_SERVICE_PROGRAMS_FILE` names an absolute JSON file with a
`programs` array. Each row pins one program file for one organization:
`org_id`, the canonical lowercase UUID; `path`, the absolute location of a
`<pack_id>.json` file; `region`, the region of its documented identity; and
`sha256`, the lowercase digest of its bytes. The digest below is a placeholder.

```json
{"programs":[
  {"org_id":"00000000-0000-4000-8000-000000000000",
   "path":"/etc/yabanin/programs/scan.check.profile.json",
   "region":"GLOBAL",
   "sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
]}
```

The gateway verifies every pinned program at startup with `remote_evaluate`
at major 1, which it grants because it runs the checks itself. A missing,
changed or mismatched file stops startup and names the path; nothing is pinned
partially. A duplicate organization and path pair, more than 256 rows and a
file above 256 KiB are refused. One file may serve several organizations, and a
pin needs no vertical assignment.

A pinned program is never a vertical and receives no chat traffic. Its check
is what lets `YABANIN_PACK_SERVICES_FILE` hold a binding for that
organization; a binding for an organization without a selected check still
stops startup. The check itself runs only from the transform of an assigned
profile, as described above.
