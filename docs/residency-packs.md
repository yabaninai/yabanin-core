---
title: Residency Policy-Packs
description: Per-request region-pin enforcement for Singapore (PDPA + MAS), India (DPDP + RBI), and Indonesia (UU PDP).
sidebar_position: 1
---

# Residency policy-packs

> **Scope:** policy-packs are typed residency-rule presets plus lineage
> hooks. They are NOT certified compliance products — Yabanin is not "HIPAA
> compliant" or "ITAR certified" because a pack exists, and marketing must never
> claim so. Certification, where needed, is a separate audit process.

Yabanin enforces **region-pin per request** for regulated jurisdictions:
Singapore (PDPA + MAS), India (DPDP + RBI), Indonesia (UU PDP), and Japan
(APPI). This document describes what is enforced, the default rules per
region, how to save settings per org via the admin API, and how residency relates
to the rest of the sovereignty stack.

## What is enforced

For every `/v1/chat/completions` request, after the final model is selected
(classifier + tier router + routing rules), the gateway runs the residency
**Enforcer** (`pkg/policy/enforcer.go`):

1. Resolve the org's `residency_region` (column on `organizations`, NULL = global).
2. If global → **free-pass** (no latency overhead, no pack evaluation).
3. If regulated but no pack is registered for that region → **fail-closed** (403).
4. The pack evaluates the model's `region` + `family` against its rules:
   - jurisdiction not allowed → **403 `residency_policy_violation`**
   - family not whitelisted → **403**
   - (IN only) blacklist hit → **hard-deny 403**
5. On allow, the response carries `X-Residency-Region` and `X-Residency-Pack`.

Fail-closed is intentional: for a regulated region, **blocking is safer than
serving through the wrong jurisdiction**.

## Default rules

| Region | Pack ID | Allowed jurisdictions | Allowed families | Data residency | Blacklist |
|--------|---------|-----------------------|------------------|----------------|-----------|
| SG | `sg_pdpa_mas` | SG, EU | openai, anthropic, sovereign_sg, open_weights | SG | — |
| IN | `in_dpdp_rbi` | IN, SG | openai, anthropic, sovereign_in, open_weights | IN | CN |
| ID | `id_pdp` | ID, SG | openai, anthropic, sovereign_id, open_weights | ID | — |
| JP | `jp_appi` | JP | openai, anthropic, sovereign_jp, open_weights | JP | — |

The JP preset permits models registered with region `JP` by default. The
gateway evaluates registered metadata; it does not independently verify a
provider's datacenter, storage, subprocessors, or transfer arrangements.
Review those independently before assigning a model's region or changing an
allowlist. The pack name is not a legal determination.

## Per-organization settings

The residency region selects a registered rule set for gateway requests.
The root-only policy pack API stores configuration in `policy_packs`.
The gateway evaluates the built-in defaults even when a saved record has
`enabled: true`. Saving a different jurisdiction list does not change where
the gateway sends requests.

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
- [Air-gap / on-prem](onprem/install-guide.md) provides deployment components;
  verify actual egress and dependencies to establish isolation.
- [Model registry](sovereign-models.md) records model metadata used by policy.
  A family allowlist does not establish legal approval of a provider.
