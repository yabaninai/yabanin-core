---
title: Residency Policy-Packs
description: Regional request policies for Singapore, India, Indonesia and Japan.
sidebar_position: 1
---

# Residency policy-packs

> **Scope** — policy-packs are typed residency-rule presets plus lineage
> hooks. They are NOT certified compliance products — Yabanin is not "HIPAA
> compliant" or "ITAR certified" because a pack exists, and marketing must never
> claim so. Certification, where needed, is a separate audit process.

Yabanin enforces **region-pin per request** for Singapore (PDPA + MAS),
India (DPDP + RBI), Indonesia (UU PDP), and Japan
(APPI). This document describes what is enforced, the default rules per
region, how to save settings per org via the admin API, and how residency relates
to the rest of the sovereignty stack.

## What is enforced

With a database and an organization ID, the gateway runs the residency
**Enforcer** (`pkg/policy/enforcer.go`) after model selection for
`/v1/chat/completions`. The handler passes the selected model's
registered `provider` as its family.

1. Resolve the org's `residency_region` (column on `organizations`, NULL = global).
   A lookup error denies the request.
2. A global organization skips pack evaluation.
3. If regulated but no pack is registered for that region → **fail-closed** (403).
4. The pack evaluates the model's region and family against its rules.
   - jurisdiction not allowed → **403 `residency_policy_violation`**
   - family not whitelisted → **403**
   - (IN only) blacklist hit → **hard-deny 403**
5. On allow, the response carries `X-Residency-Region` and `X-Residency-Pack`.

A denied request returns before the upstream call. If the organization lookup
fails during shadow dispatch, the gateway suppresses the shadow copy.

## Default rules

All four defaults come from the shipped JSON membership files.

| Region | Pack ID | Allowed jurisdictions | Allowed families | Data residency | Blacklist |
|--------|---------|-----------------------|------------------|----------------|-----------|
| SG | `sg_pdpa_mas` | SG, EU | openai, azure-openai, anthropic, sovereign_sg, open_weights | SG | — |
| IN | `in_dpdp_rbi` | IN, SG | openai, azure-openai, anthropic, sovereign_in, open_weights | IN | CN |
| ID | `id_pdp` | ID, SG | openai, azure-openai, anthropic, sovereign_id, open_weights | ID | — |
| JP | `jp_appi` | JP | openai, azure-openai, anthropic, sovereign_jp, open_weights | JP | — |

The JP preset permits models registered with region `JP` by default. The
gateway evaluates registered metadata and does not independently verify a
provider's datacenter, storage, subprocessors, or transfer arrangements.
Review those independently before assigning a model's region or changing an
allowlist. The pack name is not a legal determination.

## Gateway startup

A database-backed gateway loads `sg_pdpa_mas.json`, `in_dpdp_rbi.json`,
`id_pdp.json` and `jp_appi.json` at startup and checks them against the published SHA-256
digests. If a required file is missing or its digest does not match, startup
fails. A gateway with neither a database nor operator-pinned packs needs no
residency assets.

`make release-artifacts` includes all four residency files, all seven
[vertical assets](vertical-profiles.md#install-and-verify) and the synthetic
[emission-factor pack](usage-and-impact.md#emission-factor-packs-data-with-explicit-uncertainty)
in the standalone binaries' `SHA256SUMS`. Verify the release before
installation. Copy the whole `packs` tree next to `yabanin` or
`yabanin-gateway`. Keep the files together when rolling back. Use an empty
release directory when the shipped profiles change. Rebuilding leaves
customized or unexpected files untouched and stops if the existing inventory
differs.

Gateway images already include all three directories. To use a different
directory for the shipped files, set `YABANIN_RESIDENCY_ASSETS` to an absolute
path to the directory containing all four JSON files. An empty value is invalid.
The gateway never searches the working directory or the source checkout.
For development with `go run`, set both paths from the repository root.

```bash
export YABANIN_RESIDENCY_ASSETS="$PWD/packs/residency"
export YABANIN_VERTICAL_ASSETS="$PWD/packs/verticals"
```

### Override selected packs

Operator-pinned packs require a database. Set both `YABANIN_RESIDENCY_PACK_DIR`
and `YABANIN_RESIDENCY_PACK_PINS`. Use an absolute directory and a comma-separated
list of `pack_id=sha256` entries with lowercase digests and no spaces. Only the
pack IDs listed in `YABANIN_RESIDENCY_PACK_PINS` are read from that directory and
checked against the supplied digests. Each unselected file is still
required and is checked against its published digest in the default asset
directory.

To use all four shipped files as explicit overrides, place them in the directory
below and use their published pins. To override only one pack, supply only its
entry and use the trusted digest of your replacement file.

```bash
export YABANIN_RESIDENCY_PACK_DIR=/opt/yabanin/residency-overrides
export YABANIN_RESIDENCY_PACK_PINS='sg_pdpa_mas=cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b,in_dpdp_rbi=ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076,id_pdp=f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac,jp_appi=4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e'
```

A missing or mismatched override fails startup. A running gateway keeps its loaded snapshot even if the
files change. To roll back, restore the previous trusted files and matching pins
and restart, or unset both override variables and restart with the shipped files.

### Go initialization

`NewSingaporePack`, `NewIndiaPack`, `NewIndonesiaPack` and `NewJapanPack`
each load one file from `YABANIN_RESIDENCY_ASSETS` or the executable's
`packs/residency` directory and verify its published digest. The constructors
ignore the gateway's `YABANIN_RESIDENCY_PACK_DIR` and
`YABANIN_RESIDENCY_PACK_PINS` settings.

For explicit initialization, call `LoadResidencyDefaults(dir, pins)` with
an absolute directory and a Go `map[string]string` from pack ID to lowercase
SHA-256 digest. Only listed packs come from that directory. All others use
shipped files and digests. To verify all shipped files at startup, call
`LoadResidencyDefaults("", nil)`. Handle any error before using the packs.

Each instance keeps the first load result, including a failure. Constructors
load immediately. A zero-value pack loads on its first `DefaultRules` or
`Evaluate` call. If loading fails, the pack denies requests even when
`Evaluate` receives a rule override. After restoring or replacing a file,
create a new instance to load it again. Keep the pack as a pointer and
avoid copying it after first use.

### Transfer and check a decision offline

The checkout includes all four files. For a host without the checkout, package
them locally on Linux with Python 3. The command creates a new archive and
refuses to replace an existing one.

```bash
python3 scripts/residency_bundle.py residency.tar && sha256sum residency.tar
```

Compare the archive digest with a trusted copy on the destination before
extracting it. Extract into a new directory, check the files and keep the
trusted pins above. The tar contains the four residency packs, LICENSE, NOTICE
and SHA256SUMS, not the vertical assets or the emission-factor pack. For a
container, mount the verified directory read-only and use the absolute path
inside the container.

```bash
mkdir residency-preview &&
tar -xf residency.tar -C residency-preview &&
(cd residency-preview && sha256sum --check SHA256SUMS) &&
yb evaluate residency --dir "$PWD/residency-preview/packs/residency" \
  --pack-id sg_pdpa_mas --region SG --model-region EU --family openai \
  --expected-digest cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b
```

The example returns `allowed: true`. Repeat with `--model-region US` for
`allowed: false` and the violation `jurisdiction:US`. Both decisions exit
successfully. Read the JSON field `allowed` before acting on a result.
Invalid input or a failed read exits with an error. The CLI evaluates the
specified local file with no organization override. It leaves the gateway
unchanged. The CLI can evaluate a locally authored membership document
for another region. The gateway accepts external files only for
`sg_pdpa_mas` in SG, `in_dpdp_rbi` in IN, `id_pdp` in ID and `jp_appi` in JP. A CLI decision cannot
confirm gateway acceptance or live enforcement.

### Compare a proposed change before restart

Keep the previously approved directory intact. Place the proposed file
with the same pack ID and region in a separate directory and obtain its
SHA-256 from a trusted source. Files with the same `pack_version` and
different bytes are rejected. Set `NEXT_SHA256` to the approved digest of
the proposed file. This example checks whether the new Singapore rule
still permits the EU destination.

```bash
yb evaluate residency --dir "$PWD/proposed" --pack-id sg_pdpa_mas \
  --region SG --model-region EU --family openai \
  --expected-digest "$NEXT_SHA256" \
  --previous-dir "$PWD/residency-preview/packs/residency" \
  --expected-previous-digest cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b
```

The top-level fields describe the proposal. `previous` contains the
earlier decision on the same input. `decision_changed` is true if the
allowance, reason or ordered violations differ. A new version with the
same decision reports false. Both inputs must verify before any result
is printed. The command leaves the gateway and organization settings
untouched.

## Per-organization settings

In organization settings or the onboarding wizard, select Singapore (SG),
India (IN), Indonesia (ID) or Japan (JP). The selected region determines
which verified rule set the gateway applies to requests.
The root-only policy pack API stores configuration separately in `policy_packs`.
The gateway enforcer does not read those overrides, even from enabled records.
It evaluates the verified file for the selected region with no organization
override. Go callers can still pass an explicit override
when evaluating a pack directly. Saving a different jurisdiction list through
the admin API does not change where the gateway sends requests.

Updating the active record retains its UUID. Omitting `enabled` enables the
record. An unconditional PUT with `enabled: false` replaces the active
record's configuration and pack ID with the supplied values, then disables
it. Use DELETE to disable the record while retaining its configuration. A later enabled write creates a new active UUID.
DELETE requires the active record UUID under the same organization. A
disabled, unknown or differently scoped UUID returns HTTP 404 when
no condition is supplied.

For concurrent edits, send `If-None-Match: *` on an enabled PUT to add
a record only if that region is free. On DELETE, copy the row's exact
UTC `updated_at` string into `If-Match`, including its double quotes.
Preserve all fractional digits. Both operations return HTTP 412 if the
condition fails. Reload the list before deciding whether to try again.
The dashboard requires a timestamp to disable a record. Undo creates a
new record only for the most recently disabled pack in a free region.
If another operator adds and then disables a replacement, the earlier
Undo returns HTTP 412. A tie in the recorded disable times also prevents
an undo.

To restore a disabled record, send the same conditional PUT with
`{"restore_id":"<disabled record UUID>"}` as the entire body. The server
copies the original pack ID, version and JSON within that organization and
region. This preserves large numeric values even when the browser cannot
represent them exactly. A missing, active or out-of-scope source returns
HTTP 412 without disclosing whether another organization owns it.

```bash
# Set org residency region
curl -X PUT http://admin/api/organizations/$ORG_ID/residency \
  -H 'Content-Type: application/json' \
  -d '{"residency_region":"SG"}'

# Save a configuration for SG
curl -X PUT http://admin/api/organizations/$ORG_ID/policy-packs/SG \
  -H 'Content-Type: application/json' \
  -d '{"pack_id":"sg_pdpa_mas","config":{"allowed_jurisdictions":["SG","EU"]}}'

# List active records
curl http://admin/api/organizations/$ORG_ID/policy-packs
```

To clear enforcement for an org, set `residency_region` to `""`.

## Metrics

- `gateway_residency_enforcement_total{region,decision}` — allowed / denied
- `gateway_residency_remap_total{region}` — denied → in-region remap
- `gateway_residency_evaluation_seconds{pack_id}` — pack eval latency

## Relationship to the rest of the sovereignty stack

Residency rules constrain routing using model registry metadata. They do not
provide network egress guarantees or prove the physical location of inference,
storage, logs, or backups.

- [Lineage](lineage.md) signs recorded routing evidence. Its evidence tiers
  distinguish declarations from stronger attestations.
- [Multi-region deployment](multi-region.md) requires an operator-designed
  topology. Database row-level security controls access, not storage geography.
- [Air-gap / on-prem](onprem/install-guide.md) provides deployment components.
  Verify actual egress and dependencies to establish isolation.
- [Model registry](sovereign-models.md) records model metadata used by policy.
  A family allowlist does not establish legal approval of a provider.
