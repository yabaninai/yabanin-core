# Organization access audit — role/grant operations and retained SSO/SCIM (CUI-03-01)

Audit-only reconciliation of every organization role/grant/membership operation
and the retained SSO/SCIM capabilities, against source commit
`0312192117419934dd215704a77b25634bdb1526` (origin/main HEAD of this
worktree). No product code changed for this audit; companion artifact:
`docs/ui-grant-scope-matrix.md` / `.json` (regenerated to the same base).

**Derivation.** Handler operations are derived mechanically from the router
mount files, not from docs: `python3 scripts/capability_inventory.py` (default
`--root` is this checkout; it reads `services/admin/handlers`,
`docs/api/admin.openapi.yaml` and the recorded inventory
`docs/ui-capability-matrix.json`) walks every `r.Get/Post/Put/Patch/Delete`
registration site, deduplicates method+path pairs, and diffs them against the
recorded capability inventory and the OpenAPI operation set. At this base it
records **322 registration sites and 320 unique registered method+path
pairs**; the OpenAPI document carries **292 operations over 199 paths**; 28
registered pairs are absent from OpenAPI (below). The dashboard nav gates are
`NAV_SECTIONS` in `web/dashboard/src/App.tsx` (declaration `App.tsx:84`,
entries `App.tsx:88`–`App.tsx:154`) and each operation's dashboard caller is
the API client function in `web/dashboard/src/api/` that issues the matching
path. Coverage families (F01–F14) follow the coordination plan's UI coverage
index; the audit binds only its family names (F05 Identity and access, F06
Keys and credentials, F09 Agents and tools, F12 Organization operations, F13
Authentication administration).

**Citation policy.** Every `file:line` citation resolves exactly at the base
commit above (this worktree's HEAD). Citations point at registrations, guards,
denial paths and tests — never at UI labels alone.

**Inventory mismatches (pre-existing, reported not fixed):**

- 3 routes registered but absent from the inventory script's list:
  `GET /api/admin/dimensions/report` and `GET/PUT
  /api/admin/dimensions/report-presets` (`services/admin/handlers/
  router_dimensions.go` — not in `scripts/capability_inventory.py`'s
  per-mount file list).
- 28 registered method+path pairs absent from `docs/api/admin.openapi.yaml`:
  the whole `/auth/*` SSO plane (`GET /auth/oidc/login`, `GET
  /auth/oidc/callback`, `GET /auth/saml/{login,metadata,slo}`,
  `POST /auth/saml/{acs,slo}`, `POST /auth/ee/session`), `GET /metrics`,
  `POST /v1/feedback`, `GET
  /api/feedback/export`, the reseller/sovereign/template surfaces
  (`/api/reseller-pricing*`, `/api/orgs/{id}/resale-pricing`,
  `/api/sovereign/*`, `/api/templates/*`), retrain status, inventory
  list/imports, and `/api/regions`. OpenAPI's `/auth/*` covers only `login`
  (`docs/api/admin.openapi.yaml:509`), `logout` (`:525`) and `csrf` (`:640`).

**Enforcement anchors (unchanged at this base):** `RequireOrgPermission`
(`services/admin/handlers/roles_authz.go:138`; 400 no-org-target
`roles_authz.go:147`, 403 `roles_authz.go:152`), `RequireOrgRole`
(`roles_authz.go:113`; 403 `roles_authz.go:127`), `RequireGlobalAuditRead`
(`roles_authz.go:186`; 403 `roles_authz.go:204`), `MustBeRoot`
(`pkg/adminauth/auth.go:466`; 403 `pkg/adminauth/auth.go:471`), service-key
`AuthFromHeader` (`pkg/adminauth/auth.go:496`). The protected chain mounts
session auth + CSRF at `services/admin/handlers/router.go:764` and
`router.go:765`; unknown routes answer a JSON 404 at `router.go:770`; the
root group mounts `MustBeRoot` at `router.go:787` and `OrgScopeMiddleware`
at `router.go:794`.

---

## A. Membership / role / invite operations (F05)

Route group `services/admin/handlers/router_orgs.go:15-25`: one
`RequireOrgPermission(members.manage)` group (`router_orgs.go:15`); SCIM tokens share the
same gate (`services/admin/handlers/router_scim.go:47`).

| Operation (route, method) | Handler | Registered | OpenAPI | Dashboard caller | Grant | Scope | Evidence |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `GET /api/organizations/{id}/members` | `roles_handlers.go:21` | `router_orgs.go:16` | `docs/api/admin.openapi.yaml:1370` | `api/members.ts:111` | org-permission `members.manage` | org-bound (org from path, checked by `OrgScopeMiddleware`, `router.go:794`) | `roles_authz_test.go:83` |
| `POST /api/organizations/{id}/members` | `roles_handlers.go:40` | `router_orgs.go:17` | `docs/api/admin.openapi.yaml:1370` | `api/members.ts:116` | org-permission `members.manage` | org-bound | `roles_authz_test.go:30` (root), `:41` (invalid role), `:50` (duplicate) |
| `PUT /api/organizations/{id}/members/{userID}` | `roles_handlers.go:88` | `router_orgs.go:18` | `docs/api/admin.openapi.yaml:1385` | `api/members.ts:120` | org-permission `members.manage` | org-bound; self-edit and above-rank changes rejected (`roles_handlers.go:159`) | `roles_authz_test.go:60` |
| `DELETE /api/organizations/{id}/members/{userID}` | `roles_handlers.go:128` | `router_orgs.go:19` | `docs/api/admin.openapi.yaml:1385` | `api/members.ts:124` | org-permission `members.manage` | org-bound; same self/above-rank rejection | `roles_authz_test.go:71` |
| `GET /api/organizations/{id}/members/invites` | `invites.go:88` | `router_orgs.go:22` | `docs/api/admin.openapi.yaml:1403` | `api/members.ts:149` | org-permission `members.manage` | org-bound | `invites_test.go:242` |
| `POST /api/organizations/{id}/members/invite` | `invites.go:112` | `router_orgs.go:23` | `docs/api/admin.openapi.yaml:1411` | `api/members.ts:155` | org-permission `members.manage` | org-bound; own-email 400, already-member 409, duplicate-active 409 (`invites.go:110-111`) | `invites_test.go:161`, `:176`, `:196`, `:208`, `:216` |
| `POST .../invites/{inviteID}/resend` | `invites.go:202` | `router_orgs.go:24` | `docs/api/admin.openapi.yaml:1421` | `api/members.ts:159` | org-permission `members.manage` | org-bound | none dedicated |
| `POST .../invites/{inviteID}/revoke` | `invites.go:230` | `router_orgs.go:25` | `docs/api/admin.openapi.yaml:1432` | `api/members.ts:163` | org-permission `members.manage` | org-bound | none dedicated |
| `GET /invite/{token}` (public page) | `invites.go:282` | `router_public.go:133` | `docs/api/admin.openapi.yaml:1581` | none (public HTML page) | unauthenticated (token IS the credential) | token-bound, org resolved from token | `invites_test.go` (`TestInviteRoutes_NoCapability` at `:223`) |
| `POST /invite/{token}` (accept) | `invites.go:330` | `router_public.go:134` | `docs/api/admin.openapi.yaml:1581` | none (public HTML page) | unauthenticated one-time token | token consumed on accept | `invites_test.go` (accept flow) |

Invite one-time secret handling: the create response carries the invite PATH
once ("the only time the raw token leaves the server", `invites.go:107-111`).

Developer CRUD is registered only when the portal store is wired
(`router_orgs.go:26-30`), under the same `members.manage` gate:

| Operation | Handler | OpenAPI | Dashboard caller | Evidence |
| --- | --- | --- | --- | --- |
| `GET /api/organizations/{id}/developers` | `portal.go:386` | `docs/api/admin.openapi.yaml:1605` | `api/members.ts:130` | none dedicated |
| `POST /api/organizations/{id}/developers` | `portal.go:408` | `docs/api/admin.openapi.yaml:1605` | `api/members.ts:135` | none dedicated |
| `PUT /api/organizations/{id}/developers/{userID}` | `portal.go:460` | `docs/api/admin.openapi.yaml:1605` | `api/members.ts:139` | none dedicated |
| `DELETE /api/organizations/{id}/developers/{userID}` | `portal.go:494` | `docs/api/admin.openapi.yaml:1605` | `api/members.ts:143` | none dedicated |

**Ownership:** the four member mutations plus invite lifecycle are the
primary CUI-03-02 candidates (mutation + reauthorization + audit).
`rejectMemberChange` (`roles_handlers.go:159`) already supplies the
above-rank/self-edit denial; `LockedMembershipInTx` (see "On main, plan
binding pending") is the transactional reauthorization hook the mutation
should ride.

## B. Platform identity CRUD (F05/F13)

All root-only (`router_orgs.go:41-59` under the `MustBeRoot` group,
`router.go:787`); orgless/global scope by design.

| Operation | Handler | Registered | OpenAPI | Dashboard caller | Evidence |
| --- | --- | --- | --- | --- | --- |
| `GET/POST /api/organizations` | `crud.go:201` / `crud.go:221` | `router_orgs.go:41-42` | `docs/api/admin.openapi.yaml:2150` | `api/orgs.ts:18` / `:26` | `handler_test.go`, `sort_int_test.go` |
| `GET/PUT/DELETE /api/organizations/{id}` | `crud.go:246` / `crud.go:262` / `crud.go:311` | `router_orgs.go:43-45` | `docs/api/admin.openapi.yaml:2161` | `api/orgs.ts:22` / `:35` / `:40` | `handler_test.go` |
| `GET/POST /api/teams`, `GET/PUT/DELETE /api/teams/{id}` | `crud.go:327`, `crud.go:348`, `crud.go:378`, `crud.go:394`, `crud.go:423` | `router_orgs.go:48-52` | `docs/api/admin.openapi.yaml:2183`, `:2194` | `api/members.ts:83` (list), `api/budgets.ts:74` (list); no create/update/delete caller | `handler_test.go`, `team_budget_handlers_test.go` |
| `GET /api/admin-users` | `admin_users.go:51` | `router_orgs.go:55` | `docs/api/admin.openapi.yaml:2680` | `api/admins.ts:18` | `handler_test.go`, `sort_int_test.go` |
| `POST /api/admin-users` | `admin_users.go:72` (audit `:109`) | `router_orgs.go:56` | `docs/api/admin.openapi.yaml:2680` | `api/admins.ts:22` | `admin_users_test.go:51`, `:76` |
| `GET /api/admin-users/{id}` | `admin_users.go:115` | `router_orgs.go:57` | `docs/api/admin.openapi.yaml:2691` | `api/admins.ts` (detail via list) | none |
| `PUT /api/admin-users/{id}` | `admin_users.go:131` (audit `:160`) | `router_orgs.go:58` | `docs/api/admin.openapi.yaml:2691` | `api/admins.ts:26` | none |
| `DELETE /api/admin-users/{id}` | `admin_users.go:166` (audit `:176`) | `router_orgs.go:59` | `docs/api/admin.openapi.yaml:2691` | `api/admins.ts:30` | none |

**Ownership:** admin-user update/delete are CUI-03-02 candidates (audited
mutations without dedicated tests); org/team CRUD is a lower-priority
CUI-03-04 surface (root-only, orgless — cross-org object-ID checks apply to
the per-org reads instead).

## C. Keys, credentials, budgets, whitelist (F06/F09)

Route group `services/admin/handlers/router_keys.go:16-59`: api-keys under
`keys.manage` (`router_keys.go:16-23`), agent keys under `agent_keys.manage`
(`router_keys.go:25-40` with budgets `router_keys.go:32-34`), agent profiles
(`router_keys.go:47-51`), model whitelist (`router_keys.go:54-59`).

| Operation | Handler | Registered | OpenAPI | Dashboard caller | Grant | Scope | Evidence |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `GET/POST /api/api-keys`, `GET/PUT/DELETE /api/api-keys/{id}` | `crud.go:469`, `crud.go:503` (audit `:588`), `crud.go:594`, `crud.go:625`, `crud.go:811` | `router_keys.go:17-23` | `docs/api/admin.openapi.yaml:928`, `:939` | `api/keys.ts:37`, `:46`, `:62`, `:67` | org-permission `keys.manage` | org-bound | `handler_test.go`, `keys_onboarding_int_test.go` |
| `PUT /api/api-keys/{id}/labels` | `api_key_labels.go:37` | `router_keys.go:21` | `docs/api/admin.openapi.yaml:961` | `api/keys.ts:71` | org-permission `keys.manage` | org-bound | `api_key_labels_test.go:13` |
| `POST /api/api-keys/{id}/rotate` | `crud.go:774` (audit + child-session-key revocation `:803-805`) | `router_keys.go:22` | `docs/api/admin.openapi.yaml:969` | `api/keys.ts:56` | org-permission `keys.manage` | org-bound; rotation purges resolver keys and revokes child session keys | `handler_test.go`, `api_key_expiry_test.go` |
| `GET/POST /api/agent-keys`, `GET /api/agent-keys/{id}`, `POST .../revoke` | `services/admin/handlers/agentkeys.go:151`, `services/admin/handlers/agentkeys.go:21`, `services/admin/handlers/agentkeys.go:170`, `services/admin/handlers/agentkeys.go:185` | `router_keys.go:26-31` | `docs/api/admin.openapi.yaml:979`, `:996`, `:1004` | `api/agentKeys.ts:29`, `:88`, `:96` | org-permission `agent_keys.manage` | org-bound | `agentkeys_test.go:30`, `:63`, `:73`, `:83` |
| `POST /api/agent-keys/delegate` | `services/admin/handlers/agentkeys.go:222` | `router_keys.go:29` | `docs/api/admin.openapi.yaml:990` | dashboard uses create flows (`api/agentKeys.ts:88`) | org-permission `agent_keys.manage` | org-bound | `agentkeys_test.go`, `agentkeys_delegation_budget_test.go` |
| `GET/PUT/DELETE /api/agent-keys/{id}/budget` | `services/admin/handlers/agent_budgets.go:19`, upsert, `services/admin/handlers/agent_budgets.go:177` | `router_keys.go:32-34` | `docs/api/admin.openapi.yaml:1012` | `api/agentKeys.ts:100`, `:104`, `:108`; rollback in `api/audit.ts:119-123` | org-permission `agent_keys.manage` | org-bound | upsert: `agentkeys_delegation_budget_test.go:139`, `:155`, `:171`; GET/DELETE: none |
| `GET/POST/PUT/DELETE /api/agent-profiles*` | `services/admin/handlers/agentkeys.go` (profiles section) | `router_keys.go:47-51` | `docs/api/admin.openapi.yaml:2480` | `api/agentKeys.ts:56`, `:61`, `:65`, `:69` | org-permission `agent_keys.manage` | org-bound | none dedicated |
| `GET/POST/DELETE /api/whitelist/api-keys/{target_id}[/{model_name}]` | `services/admin/handlers/whitelist.go:56`, `:77`, `:165` | `router_keys.go:54-56` | `docs/api/admin.openapi.yaml:2630`, `:2645` | `api/members.ts:87-95`; rollback `api/audit.ts:127-131` | org-permission `keys.manage` | org-bound via target key | `handler_test.go` |
| `GET/POST/DELETE /api/whitelist/teams/{target_id}[/{model_name}]` | `services/admin/handlers/whitelist.go:230`, `:251`, `:324` | `router_keys.go:57-59` | `docs/api/admin.openapi.yaml:2654`, `:2669` | `api/members.ts:99-107`; rollback `api/audit.ts:135-139` | org-permission `keys.manage` | org-bound via target team | `handler_test.go` |
| MC-1 `PUT/GET/DELETE /api/organizations/{id}/mcp/servers/{name}/credential` | `mcp_credentials_handlers.go:102`, `:145`, `:164` (503 guard `:90`) | `router_mcp.go:54-56` | `docs/api/admin.openapi.yaml:2294` | `pages/McpCredentialsPage.tsx:268`, `:296`, `:312` | root-session (org-scoped) | org-bound, one credential per server, encrypted at rest, masked reads | `ui_actions_inventory_test.go` gateway notes; MC-1 handler covered via matrix negative controls |
| MC-4 `GET /api/organizations/{id}/mcp/user-credentials`, `DELETE .../{server}/{agent_id}` | `mcp_user_credentials.go:33`, `:48` (503 until wired, `:27`; wired at `services/run/admin.go:574`) | `router_mcp.go:57-58` | `docs/api/admin.openapi.yaml:2320`, `:2341` | `pages/McpCredentialsPage.tsx:432`, `:443`; client `api/mcpCredentials.ts:143`, `:151` | root-session | org-bound; masked list, audited revocation (`mcp_user_credentials.go:12-16`) | deployed-store coverage via `scim_mcp_regression_fixtures_int_test.go` |

**Ownership:** the API-key and agent-key create/rotate/revoke journeys plus
MC-1/MC-4 credential management are the CUI-03-03 candidates (one-time secret
display is already the server contract; see below). Whitelist and budget
deny/cross-org variants are CUI-03-04 probes.

## D. SCIM (F13) — retained capability

Org-scoped token administration (root or org owners through
`members.manage`, `router_scim.go:47-50`; token metadata lists, raw value
shown exactly once — `scim_tokens_admin.go:5-11`, issue at
`scim_tokens_admin.go:28`, list `:66`, revoke `:88`):

- `GET/POST /api/organizations/{id}/scim/tokens` — `docs/api/admin.openapi.yaml:1444`;
  `DELETE .../{tokenID}` — `docs/api/admin.openapi.yaml:1460`. No dashboard client: the SCIM token
  screen does not exist in `web/dashboard/src/api/` (grep for `scim/tokens`
  returns nothing) — API/docs-only surface.

RFC 7644 provisioning server (`services/admin/handlers/router_scim.go:19-42`)
mounted at `/scim/v2/**` behind `scimAuthMiddleware`
(`services/admin/handlers/scim.go:186` — org-scoped bearer token) and
`scimAuditMiddleware` (`services/admin/handlers/scim.go:235`). Fourteen endpoints, handlers in
`services/admin/handlers/scim.go`: `ServiceProviderConfig` (`services/admin/handlers/scim.go:544`),
`Schemas` (`services/admin/handlers/scim.go:672`), `ResourceTypes` (`services/admin/handlers/scim.go:698`), `Users`
list/create (`services/admin/handlers/scim.go:769`, `services/admin/handlers/scim.go:856`), `Users/{id}` get/put/patch/delete
(`services/admin/handlers/scim.go:886`, `services/admin/handlers/scim.go:903`, `services/admin/handlers/scim.go:953`, `services/admin/handlers/scim.go:1077`), `Groups`
list/create (`services/admin/handlers/scim.go:1128`, `services/admin/handlers/scim.go:1177`), `Groups/{id}` get/patch/delete
(`services/admin/handlers/scim.go:1154`, `services/admin/handlers/scim.go:1217`, `services/admin/handlers/scim.go:1341`). OpenAPI documents all of
them (`docs/api/admin.openapi.yaml:1472`, `docs/api/admin.openapi.yaml:1478`,
`docs/api/admin.openapi.yaml:1484`, `docs/api/admin.openapi.yaml:1490`,
`docs/api/admin.openapi.yaml:1503`, `docs/api/admin.openapi.yaml:1540`,
`docs/api/admin.openapi.yaml:1553`). Evidence: `scim_test.go` (unit),
`scim_deploy_int_test.go`, `scim_deploy_errors_int_test.go`,
`scim_deploy_pagination_int_test.go`, `scim_mcp_regression_fixtures_int_test.go`
(deployed-store integration incl. token lifecycle).

**Ownership:** SCIM token issue/revoke is a CUI-03-03 candidate (one-time
secret display); SCIM-backed membership changes are a CUI-03-02 candidate
(mutation + audit via `scimAuditMiddleware`).

## E. Retained SSO (F13) — session auth plus opt-in federation

Public auth plane `services/admin/handlers/router_public.go`: login page and
handler `router_public.go:74`/`router_public.go:76`, logout
`router_public.go:77`/`router_public.go:81`, CSRF `router_public.go:84`, OIDC
mount `router_public.go:94-96`, SAML mount `router_public.go:104-111`
(SLO `router_public.go:110-111`), EE session exchange
`router_public.go:122-123`, invite page `router_public.go:133-134`.
Handlers: `services/admin/handlers/auth.go:24` (login page),
`services/admin/handlers/auth.go:35` (CSRF token),
`services/admin/handlers/auth.go:58` (login),
`services/admin/handlers/auth.go:148` (logout);
`services/admin/handlers/oidc.go:28` (OIDCLogin),
`services/admin/handlers/oidc.go:55` (OIDCCallback);
`services/admin/handlers/auth_saml.go:33` (metadata),
`services/admin/handlers/auth_saml.go:54` (SAMLLogin),
`services/admin/handlers/auth_saml.go:96` (ACS),
`services/admin/handlers/auth_saml.go:215` (SLO).

Disposition at this base:

- **Retained and gated by configuration:** every federation endpoint is
  opt-in — OIDC mounts/registers only when the OIDC client is configured
  (`h.oidcClient != nil` guard), SAML only when `h.samlSP != nil`, and the EE
  session exchange only when the EE internal token is set
  (`eeInternalToken`). Session auth itself (login/logout/CSRF) is always
  present; CSRF is enforced on the whole protected chain
  (`router.go:765`).
- **Core keeps the full SSO/SCIM implementation** — handlers, middleware,
  config plumbing and tests are Apache-side (`auth_saml_test.go`,
  `auth_saml_boundary_test.go`, `auth_saml_compat_test.go`,
  `auth_saml_invariants_test.go`, `auth_saml_recovery_test.go`,
  `auth_saml_resources_test.go`, `oidc_test.go`, `oidc_boundary_test.go`,
  `auth_test.go`, `auth_guard_test.go`, `csrf_test.go`,
  `session_revocation_replicas_int_test.go`). Enterprise consumes these
  contracts; the protocol callback is not a dashboard page.
- **OpenAPI gap (reported, not fixed):** the OIDC/SAML/EE-session routes are
  registered but absent from `docs/api/admin.openapi.yaml` (part of the 28
  registered-not-in-OpenAPI pairs above); only `login`/`logout`/`csrf` are
  documented (`docs/api/admin.openapi.yaml:509`, `docs/api/admin.openapi.yaml:525`,
  `docs/api/admin.openapi.yaml:640`).
- **Not available here:** no dashboard screen drives OIDC/SAML configuration
  (F13 is served by docs and the admin routes); the SAML/OIDC *connection*
  settings are deployment configuration, not runtime API. Anything beyond
  this remains **unverified** in this audit — no claim is made about
  provider-specific behavior not covered by the tests above.

## F. Self / console (F01/F05)

| Operation | Handler | Registered | OpenAPI | Dashboard caller | Grant | Evidence |
| --- | --- | --- | --- | --- | --- | --- |
| `GET /api/me` | `me.go:57` | `router_console.go:22` | `docs/api/admin.openapi.yaml:583` | `hooks/usePermissions.ts:63` | any admin session | none dedicated |
| `GET/POST /api/me/onboarding` | `router_console.go` handlers | `router_console.go:51-52` | `docs/api/admin.openapi.yaml:616` | `api/onboarding.ts:28`, `:42` | org-role reader or above (group gate) | `keys_onboarding_int_test.go` |

## G. Org settings (F12) — summary

The root-only settings tabs mount in `mountOrgsRoot` (`router_orgs.go:39`):
cache settings `router_orgs.go:62-63` with handlers
`cache_handlers.go:20`/`cache_handlers.go:37`; routing mode
`router_orgs.go:66-67` with `routing_handlers.go:17`/`routing_handlers.go:34`;
policy packs `router_orgs.go:70-72` with
`policy_pack_handlers.go:86`/`policy_pack_handlers.go:188`/
`policy_pack_handlers.go:310`; residency `router_orgs.go:73-74` with
`policy_pack_handlers.go:337`/`policy_pack_handlers.go:373`. Original
retention is the exception: it is org-permission-gated (`org.update`) on the
protected chain, not root-only (`router_orgs.go:32-34`, handlers
`services/admin/handlers/org_original_retention.go:21`/`services/admin/handlers/org_original_retention.go:43`). All five have
OpenAPI entries (`docs/api/admin.openapi.yaml:2715`,
`docs/api/admin.openapi.yaml:2730`, `docs/api/admin.openapi.yaml:2745`,
`docs/api/admin.openapi.yaml:2801`, `docs/api/admin.openapi.yaml:1116`) and
the dashboard caller is `OrgSettingsPage.tsx`. Full grant/scope detail,
including the BYOK `keys.manage` exception (`org_credentials.go:266`), lives
in the grant/scope matrix rows `org-settings` and `orgs` — not duplicated here.

---

## One-time secret handling (CUI-03-03 server contract)

- SCIM token: raw value returned exactly once at issue
  (`scim_tokens_admin.go:5-11`, `:28`); lists are metadata-only.
- Invite: one-time PATH in the create response (`invites.go:107-111`).
- API keys: the client supplies `key_hash`; the server never sees the raw
  key (`crud.go:503`); rotation re-uses the same contract and purges
  resolver keys + child session keys (`crud.go:803-805`).
- MC-1 server credential: encrypted at rest, masked reads
  (`mcp_credentials_handlers.go:90` 503 guard; `router_mcp.go:51-53`
  comments).
- MC-4 user credentials: masked reads + audited revocation
  (`mcp_user_credentials.go:12-16`).

## On main, plan binding pending

Two main-branch capabilities exist in source but are **not yet bound to any
plan leaf**; they are recorded here so a later assignment can claim them:

1. `adminstore.LockedMembershipInTx`
   (`pkg/adminstore/membership.go:82`) — transactional, row-locked membership
   read for mutation paths ("membership lookup requires an open transaction",
   `pkg/adminstore/membership.go:83-85`). Root bypass and `admin_users.active` checks stay with the
   caller (`pkg/adminstore/membership.go:80-81`). The member mutation leaves
   (CUI-03-02 candidates) should ride this helper; the binding is pending.
2. MCP approval binding ("bind approved MCP dispatch to fresh authorization",
   commit `3afc486c`): `pkg/mcpagg/approval.go` (+ tests
   `pkg/mcpagg/approval_test.go`), `pkg/toolpolicy/fresh.go` (+ tests
   `pkg/toolpolicy/fresh_test.go`), proxy/store wiring
   (`pkg/mcpagg/proxy.go`, `pkg/mcpagg/store.go`), documented in
   `docs/mcp-gateway.md`. Approved dispatches re-check tool policy freshness
   before execution. No plan ID is bound to this work in this audit.

## Ranked residuals → packet ownership

1. **CUI-03-02 (membership/role mutation):** member update/delete have
   dedicated tests (`roles_authz_test.go:60`, `:71`) but the mutation path
   does not yet demonstrably ride `LockedMembershipInTx`; admin-user
   get/update/delete and invite resend/revoke have no dedicated tests.
   Residual: one audited mutation with reauthorization proof.
2. **CUI-03-03 (key journey + one-time secret):** server contracts exist for
   all five secret surfaces (section above), but no dashboard journey is
   verified end-to-end for MC-4 (page exists, `McpCredentialsPage.tsx:432`/
   `McpCredentialsPage.tsx:443`; store wired at `services/run/admin.go:574`) and agent-profile CRUD
   has no dedicated tests. Residual: one create/rotate/revoke journey with
   one-time display verified against the real backend.
3. **CUI-03-04 (deny paths / revocation / cross-org IDs):** enforcement
   anchors are pinned (`roles_authz.go:138`, `pkg/adminauth/auth.go:466`, matrix negative
   controls), but cross-org object-ID probes for whitelist targets, budgets
   and MC-4 `{server}/{agent_id}` are not separately pinned. Residual: the
   denied-variant proofs per packet acceptance.
4. **Documentation drift (no packet):** 28 registered pairs missing from
   OpenAPI (SSO plane, metrics, feedback, reseller/sovereign/templates,
   inventory, regions) and 3 dimensions routes missing from the inventory
   script's list — pre-existing, reported for a docs leaf, not an access
   defect.

## Unverified items

- SCIM protocol behavior against real identity providers (Okta/Entra) —
  fixtures exist in-repo (`scim_deploy_*_int_test.go`); provider-specific
  interoperability is **unverified**.
- EE session exchange (`router_public.go:122-123`) runtime behavior on
  deployments without the EE token — code path exists, guard verified in
  source, no dedicated test cited here; treated as **unverified** at this
  base.
- The dimensions report/preset endpoints (`router_dimensions.go`) — absent
  from the inventory script; grant/scope mapping exists in the matrix's
  dimensional-report handling, but their OpenAPI absence is **untriaged**.

## Owner questions

1. Should the 28 registered-not-in-OpenAPI pairs be documented in
   `admin.openapi.yaml` (docs leaf), or are they deliberately
   internal/deployment-only surfaces that should be listed as exclusions?
2. For CUI-03-02, is riding `LockedMembershipInTx` a hard acceptance
   requirement for the member-mutation leaf, or is the existing
   `rejectMemberChange` rank check sufficient for this packet?
3. The SCIM token admin surface has no dashboard client today — is a token
   screen in F13 scope for this packet, or does SCIM token management stay
   CLI/API-only?
4. Should `GetAgentBudget`/`DeleteAgentBudget` and agent-profile CRUD gain
   dedicated tests under CUI-03-03/04, or is `handler_test.go`-level coverage
   accepted as the exclusion classification?
