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
2. A global organization skips pack evaluation.
3. If regulated but no pack is registered for that region → **fail-closed** (403).
4. The pack evaluates the model's region and family against its rules.
   - jurisdiction not allowed → **403 `residency_policy_violation`**
   - family not whitelisted → **403**
   - (IN only) blacklist hit → **hard-deny 403**
5. On allow, the response carries `X-Residency-Region` and `X-Residency-Pack`.

A denied request returns before the upstream call.

## Default rules

These are the built-in Go presets used when external packs are not configured.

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

## Operator-pinned external packs preview

The gateway can load local JSON packs for SG and IN at startup. This opt-in
requires a database for organization region lookup. Each selected pack replaces its
Go preset across the deployment. Regions without a pin keep their built-in
presets. The two shipped files reproduce the defaults in the table.

Set both variables in the gateway environment. Use an absolute directory and
a comma-separated list of `pack_id=sha256` entries with lowercase digests and
no spaces. From the checkout root, use the `packs/residency` directory with
these trusted pins for the shipped files.

```bash
export YABANIN_RESIDENCY_PACK_DIR="$PWD/packs/residency"
export YABANIN_RESIDENCY_PACK_PINS='sg_pdpa_mas=cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b,in_dpdp_rbi=ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076'
```

To preview just one pack, keep only its pin. The gateway reads `sg_pdpa_mas.json`
and `in_dpdp_rbi.json` only when selected. A missing selected file or a digest
mismatch fails startup without falling back to the Go preset. A running gateway
keeps its loaded snapshot even if the files change. To roll back, restore the
previous trusted files and matching pins and restart, or unset both variables
and restart to return to the built-in presets.

With any external pin configured, an organization region lookup error blocks
the request even for an unpinned region. A failed lookup during shadow
dispatch suppresses the copy. With both variables unset, lookup
errors keep the legacy behavior of treating the organization as global. A
successful lookup of a global organization still bypasses pack evaluation.

### Transfer and check a decision offline

The checkout includes both files. For a host without the checkout, package
them locally on Linux with Python 3. The command creates a new archive and
refuses to replace an existing one.

```bash
python3 scripts/residency_bundle.py residency.tar && sha256sum residency.tar
```

Compare the archive digest with a trusted copy on the destination before
extracting it. Extract into a new directory, check the files and keep the
trusted pins above. The tar contains the two packs, LICENSE, NOTICE and
SHA256SUMS. For a container, mount the verified directory read-only and
use the absolute path inside the container.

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
for another region. This gateway preview accepts external files only for
`sg_pdpa_mas` in SG and `in_dpdp_rbi` in IN. A CLI decision cannot
confirm gateway acceptance or live enforcement.

## Per-organization settings

The residency region selects a registered rule set for gateway requests.
The root-only policy pack API stores configuration separately in `policy_packs`.
The gateway enforcer does not read those overrides, even from enabled records.
It evaluates the selected pack with no overrides, whether the pack is built in
or loaded from a pinned file. Go callers can still pass an explicit override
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
prove the physical location of inference, storage, logs, or backups.

- [Lineage](lineage.md) signs recorded routing evidence. Its evidence tiers
  distinguish declarations from stronger attestations.
- [Multi-region deployment](multi-region.md) requires an operator-designed
  topology. Database row-level security controls access, not storage geography.
- [Air-gap / on-prem](onprem/install-guide.md) provides deployment components.
  Verify actual egress and dependencies to establish isolation.
- [Model registry](sovereign-models.md) records model metadata used by policy.
  A family allowlist does not establish legal approval of a provider.
