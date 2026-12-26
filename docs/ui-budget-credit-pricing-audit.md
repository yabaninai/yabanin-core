# Budget, credit and pricing operations audit

Task: **CUI-06-01** (coordination plan `plans/CORE.md`) · base commit `0312192117419934dd215704a77b25634bdb1526` (short `031219211741`) · generated 2026-12-26.

This document inventories every budget, credit, pricing, currency, spend, cap and vertical-pack
operation reachable from the admin plane, binds each registration to its grant, spec entry,
dashboard client and test evidence, and records the residuals that CUI-06-02 through CUI-06-09
must consume. It is documentation only: no endpoint, UI element or permission is invented, and no
implementation claim is made. Every `file:line` citation resolves exactly at the base commit above.

**Method.** The registration set is derived mechanically, not by hand:
`python3 scripts/capability_inventory.py --root . --sites` (the same generator behind
[ui-capability-matrix.md](ui-capability-matrix.md)). At this base it reports **322 route
registration sites**, **320 unique method+path pairs**, **292 OpenAPI operations** across 199
paths, and `openapi_not_registered: []` (no spec operation lacks a registration). Filtering those
registrations on the audit vocabulary (`budget|credit|pricing|rates|currenc|spend|wallet|resale|
resell|meter|units|dimension|caps|carbon|topup|low-balance|ledger|grace|reservations|output-cap|
vertical`) yields **47 registration sites = 47 unique method+path pairs**, enumerated below. The
filter is deliberately wide so that family-adjacent routes (`grace`, `reservations-mode`,
`output-cap`, `verticals`) cannot be missed by keyword intuition — an earlier narrower pass
indeed missed `PUT /api/orgs/{id}/reservations-mode` and `PUT /api/orgs/{id}/output-cap`
(`services/admin/handlers/org_settings_handlers.go:67-68`).

**Scope.** This is the F07 family surface (budgets, credits, rates screens and the
`budgets/credits/currencies/pricing/orgCaps` API clients, per
`plans/ui-delivery-20261110/UI-COVERAGE.md:295-314`) plus its accepted overlaps: the F12
org-caps/spend-alert rows, the org budget settings trio, agent-key budgets, dimensional
meters/reports and the carbon vertical pack (CUI-06-09 scope,
`plans/CORE.md:3168-3176`). Verification is a cross-check in both directions:
registered-but-absent-from-spec and spec-but-absent-from-registration.

Inside tables, file names introduced with their full path in the same section are abbreviated on
repeat, like the sibling matrices; every abbreviation resolves to exactly one file under
`services/admin/handlers/`, `pkg/adminstore/`, `pkg/trcli/`, `pkg/pricing/` or `web/dashboard/src/`.

## Route inventory

### Currencies surfaces — protected session group; gates in the handlers

Mount: `router.go:723` → `mountCurrenciesRoutes` (`services/admin/handlers/currencies_handlers.go:113-120`).
Group gate: admin session + CSRF only; org/grant enforcement is per-handler.

| Operation | Registration | Grant / gate | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|---|
| GET `/api/units/spend` | currencies_handlers.go:114 → `UnitsSpend()` :186 | `requireOrgRead(PermAnalyticsRead)` :194; unknown org 404, non-member 404, member 403 | `getUnitSpendRollup` `docs/api/admin.openapi.yaml:4068` | `api/currencies.ts:254 getUnitSpendRollup` | `pages/budgets/UnitsSpendSection.tsx:80` | currencies_handlers_test.go:158-259 (denials, windows, precision :301), :829 (middleware) |
| GET `/api/budgets` | currencies_handlers.go:115 → `BudgetCaps()` :363 | `currenciesBudgetsRead` :369 — `PermBudgetsManage`; non-member 404 :134-137, member 403 :139 | `getBudgetCapsStatus` yaml:4385 | `api/currencies.ts:233 getBudgetCaps` | `pages/budgets/CapsStatusSection.tsx:50` | currencies_handlers_test.go (caps matrix), currencies_budgets int tests (pkg/adminstore) |
| GET `/api/credits/ledger` | currencies_handlers.go:116 → `CreditsLedger()` :393 | `currenciesBudgetsRead` :399 (same matrix) | `getCreditsLedgerView` yaml:4394 | `api/currencies.ts:237 getCreditsLedger` | `pages/CreditsPage.tsx:4` | currencies_handlers_test.go:435-471 |
| GET `/api/rates/catalog` | currencies_handlers.go:117 → `RatesCatalogView()` :437 | **none beyond the session group** — handler :437-459 performs no root/org/permission check; reads durable store or committed reference catalog | `getRatesCatalog` yaml:4653 | `api/currencies.ts:245 getRatesCatalog` | `pages/RatesPage.tsx:58` | currencies_handlers_test.go:495 (non-root read path) |
| POST `/api/rates/diff` | currencies_handlers.go:118 → `RatesCatalogDiff()` :465 | `requireRootForRates` :467 — root session with user id; 403 otherwise (:149-155) | `postRatesDiff` yaml:4659 | `api/currencies.ts:471 diffRatesPack` | `pages/RatesPromotionSection.tsx:76` | currencies_handlers_test.go:654 |
| POST `/api/rates/promote` | currencies_handlers.go:119 → `RatesCatalogPromote()` :518 | `requireRootForRates` :520 | `postRatesPromote` yaml:4678 | `api/currencies.ts:482 promoteRatesPack` | `pages/RatesPromotionSection.tsx:98` | currencies_handlers_test.go (promote/refusal envelope; `parseRatesRefusal` currencies.ts:500) |

`currenciesBudgetsRead` is defined at `services/admin/handlers/currencies_handlers.go:125-143`;
`requireRootForRates` at `:149-155`. Spend windows are parsed by `parseSpendWindow` (:232) with
explicit bounds validation — the half-open window contract CUI-06-07 must confirm.

### Org budget settings — protected group; gates in the handlers

Mount: `router.go:720` → `mountOrgBudgetSettingsRoutes` (`services/admin/handlers/org_settings_handlers.go:64-69`).
Gate: `orgBudgetAccess` :74 — root passes; `rootOnly` branches refuse with 403 `reservations mode
is root-only` (:85-86); otherwise org membership + `PermBudgetsManage` 403 :96; store unwired → 501 (:78-79).

| Operation | Registration | Grant | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|---|
| GET `/api/orgs/{id}/credits/grace` | org_settings_handlers.go:65 → `GetOrgBudgetSettings()` | orgBudgetAccess (member w/ `budgets.manage`, root) | `getOrgBudgetSettings` yaml:2917 | `api/orgSettings.ts:52 getOrgBudgetSettings` | `pages/budgets/BudgetSettingsSection.tsx` | org_settings_handlers_test.go:157-196 |
| PUT `/api/orgs/{id}/credits/grace` | org_settings_handlers.go:66 → `PutOrgGraceFloor()` | same | `putOrgGraceFloor` yaml:2924 | `api/orgSettings.ts:74 updateOrgGraceFloor` (via `putOrgSetting` :61) | BudgetSettingsSection.tsx | org_settings_handlers_test.go:160-191 |
| PUT `/api/orgs/{id}/reservations-mode` | org_settings_handlers.go:67 → `PutOrgReservationsMode()` | `rootOnly=true` — non-root always 403 | `putOrgReservationsMode` yaml:2990 | `api/orgSettings.ts:81-84 updateOrgReservationsMode` | BudgetSettingsSection.tsx:119 | org_settings_handlers_test.go (mock store :98, :118) |
| PUT `/api/orgs/{id}/output-cap` | org_settings_handlers.go:68 → `PutOrgDefaultOutputCap()` | orgBudgetAccess (member w/ `budgets.manage`) | `putOrgDefaultOutputCap` yaml:2998 | `api/orgSettings.ts:88-91 updateOrgDefaultOutputCap` | BudgetSettingsSection.tsx:145 | org_settings_handlers_test.go (mock store :74, :126) |

### Org caps — protected group; gates in the handlers

Mount: `router.go:721` → `mountOrgCapsRoutes` (`services/admin/handlers/caps_handlers.go:46-51`).
Gate: `orgCapsAccess` :55 — root passes; non-member 404 (resourceHidden, :70); member without
`PermBudgetsManage` 403 :73.

| Operation | Registration | Grant | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|---|
| GET `/api/orgs/{id}/caps` | caps_handlers.go:49 → `GetOrgCaps()` | orgCapsAccess | `getOrgCaps` yaml:3006 | `api/orgCaps.ts:67 getOrgCaps` | `pages/budgets/OrgCapsSection.tsx:58` | caps_handlers_test.go:142 (rights matrix), :246, :281 |
| PUT `/api/orgs/{id}/caps` | caps_handlers.go:50 → `PutOrgCaps()` | orgCapsAccess | `putOrgCaps` yaml:3013 | `api/orgCaps.ts:71 updateOrgCaps` | OrgCapsSection.tsx:90 | caps_handlers_test.go:142, :209 (validation/reason), :293 (audit journal) |

### Team budgets — protected org-permission group

Mount: `router.go:719` → `mountBilling` (`services/admin/handlers/router_billing.go:33-40`).
Group gate: `RequireOrgPermission(PermBudgetsManage)` (`router_billing.go:34`).

| Operation | Registration | Grant | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|---|
| GET `/api/teams/{id}/budget` | router_billing.go:36 → `GetTeamBudget()` | org-permission `budgets.manage` | `getTeamBudget` yaml:1086 | **none** (no `getTeamBudget` anywhere under `web/dashboard/src`; only PUT/DELETE exist, `api/budgets.ts:27/:35`) | — | team_budget_handlers_test.go:37 (harness), handler_test.go |
| PUT `/api/teams/{id}/budget` | router_billing.go:37 → `UpsertTeamBudget()` | same | `upsertTeamBudget` yaml:1093 | `api/budgets.ts:27 upsertTeamBudget` | `pages/BudgetsPage.tsx:3-10` imports | team_budget_handlers_test.go:5 (lowering below live spend), :38 |
| DELETE `/api/teams/{id}/budget` | router_billing.go:38 → `DeleteTeamBudget()` | same | `deleteTeamBudget` yaml:1100 | `api/budgets.ts:35 deleteTeamBudget` | BudgetsPage | team_budget_handlers_test.go |
| GET `/api/organizations/{id}/team-budgets` | router_billing.go:39 → `ListOrgTeamBudgets()` | group gate + `requireOrgScope(PermBudgetsManage)` in handler (`team_budget_handlers.go:220`) | `listOrgTeamBudgets` yaml:1108 | `api/budgets.ts:21 listOrgTeamBudgets` | BudgetsPage | team_budget_handlers_test.go |

Cross-org teams are hidden with 404 (`team_budget_handlers.go:232-239` — `teamInScope`).

### Org credit wallet reads — protected credits-read gate

Mount: `router_billing.go:46-48`, gate `RequireOrgPermissionCreditsRead`
(`services/admin/handlers/credit_handlers.go:372-402`): root passes; no org target 400; foreign
org 404; member without `PermBudgetsManage` 403; resolved org pinned into the request scope.

| Operation | Registration | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|
| GET `/api/orgs/{id}/credits/balance` | router_billing.go:47 → `HandleGetBalance` | `getOrgCreditBalance` yaml:2935 | `api/credits.ts:36 fetchCreditBalance` | `pages/BudgetsPage.tsx` imports; `pages/CreditsPage.tsx` | credit_handlers_test.go:103, :120; credits_org_view_test.go:38 (gate mount) |
| GET `/api/orgs/{id}/credits/transactions` | router_billing.go:48 → `HandleGetTransactions` | `listOrgCreditTransactions` yaml:2951 | `api/credits.ts:40 fetchCreditTransactions` | `pages/CreditsPage.tsx:87` | credit_handlers_test.go:152-196; credits_org_view_test.go:39 |

These two routes are DB-gated and locked to the golden walk
(`routes_inventory_test.go:218-235 dbGatedAdminRoutes`).

### Root-only money surface — root CRUD group

Mount: `router.go:801` → `mountBillingRoot` (`router_billing.go:55-82`), inside the
`MustBeRoot` group (`router.go:787`). Conditional mounts: PR1 groups mount only when the
corresponding store/handler is wired (`router_billing.go:21-31 initBillingHandlers`).

| Operation | Registration | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|
| GET `/api/organizations/{id}/spend-alert` | router_billing.go:58 | `getOrgSpendAlertSettings` yaml:2865 | `api/budgets.ts:50 getOrgSpendAlert` | `pages/BudgetsPage.tsx` imports | spend_alert_patch_fields_test.go |
| PATCH `/api/organizations/{id}/spend-alert` | router_billing.go:59 | `updateOrgSpendAlertSettings` yaml:2872 | `api/budgets.ts:60 updateOrgSpendAlert` | BudgetsPage | spend_alert_patch_fields_test.go:139 |
| GET `/api/pricing` | router_billing.go:62 | `listPricing` yaml:3795 (`:3803`) | `api/pricing.ts:22 listPricing` | `pages/models/ModelsPage.tsx:92` | pricing_handlers_test.go |
| POST `/api/pricing` | router_billing.go:63 | `createPricing` yaml:3806 | `api/pricing.ts:41 createPricingEntry` | `pages/OrgSettingsPage.tsx:520` | pricing_handlers_test.go:27, :141 |
| POST `/api/pricing/import` | router_billing.go:64 | `importPricing` yaml:3833 | **none** | — (root CLI path only, see CLI section) | pricing_handlers_test.go:64-120 (modes, dry_run, idempotency) |
| PUT `/api/pricing/{id}` | router_billing.go:65 | `updatePricing` yaml:3839 (`:3871`) | `api/pricing.ts:46 updatePricingEntry` | OrgSettingsPage.tsx:553 | pricing_handlers_test.go:142 |
| DELETE `/api/pricing/{id}` | router_billing.go:66 | `deletePricing` yaml:3880 | `api/pricing.ts:52 deletePricingEntry` | OrgSettingsPage.tsx:488 | pricing_handlers_test.go:143 |
| GET `/api/pricing/export.csv` | router_billing.go:67 | `exportPricingCSV` yaml:3898 | `api/pricing.ts:59 pricingExportCsvUrl` | OrgSettingsPage.tsx:942 | pricing_handlers_test.go |
| POST `/api/orgs/{id}/credits/topup` | router_billing.go:72 (if credits wired) | `topUpOrgCredits` yaml:2968 | `api/credits.ts:62 requestTopUp` — **client exists, no page caller found** | — | credit_handlers_test.go:30, :45 |
| GET `/api/credits/low-balance` | router_billing.go:75 (if wired) | `listLowBalanceOrgs` yaml:3910 | `api/credits.ts:50 fetchLowBalanceOrgs` | `pages/BudgetsPage.tsx:307` | credit_handlers_test.go:138 |
| PUT `/api/orgs/{id}/resale-pricing` | router_billing.go:78 | **not in spec** (acknowledged, yaml header :35) | **none** | — | **no test reference found** (see mismatch register) |
| GET `/api/reseller-pricing` | router_billing.go:79 | **not in spec** (unacknowledged) | **none** | — | **no test reference found** |
| GET `/api/reseller-pricing/{id}` | router_billing.go:80 | **not in spec** (unacknowledged) | **none** | — | **no test reference found** |
| DELETE `/api/reseller-pricing/{id}` | router_billing.go:81 | **not in spec** (unacknowledged) | **none** | — | **no test reference found** |
| GET `/api/orgs/{id}/resale-pricing` | router_billing.go:82 | **not in spec** (acknowledged, yaml header :35) | **none** | — | **no test reference found** |

### Agent-key budgets — protected org-permission group

Mount: `router.go:718` → `mountKeys`; group gate `RequireOrgPermission(PermAgentKeysManage)`
(`services/admin/handlers/router_keys.go:25,32-34`).

| Operation | Registration | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|
| GET `/api/agent-keys/{id}/budget` | router_keys.go:32 → `GetAgentBudget()` (`agent_budgets.go:14`) | `getAgentBudget` yaml:1013 | `api/agentKeys.ts:99 getAgentBudget` | `pages/BudgetsPage.tsx` imports | handler_test.go; agentkeys_delegation_budget_test.go |
| PUT `/api/agent-keys/{id}/budget` | router_keys.go:33 → `UpsertAgentBudget()` | `upsertAgentBudget` yaml:1020 | `api/agentKeys.ts:103 upsertAgentBudget` | BudgetsPage | agentkeys_delegation_budget_test.go:139 (child over headroom 409), :155 (within headroom) |
| DELETE `/api/agent-keys/{id}/budget` | router_keys.go:34 → `DeleteAgentBudget()` | `deleteAgentBudget` yaml:1027 | `api/agentKeys.ts:107 deleteAgentBudget` | BudgetsPage; `pages/keys/AgentKeysPanel.tsx:189-190` | agentkeys_delegation_budget_test.go |

Conflict/idempotency anchor for CUI-06-02: the upsert accepts an optional
`expected {absent, daily_limit_cents}` as an atomic compare-and-set (stale rollback → 409 with
current state) and validates delegated-child caps against parent headroom inside an
advisory-locked transaction (`services/admin/handlers/agent_budgets.go:40-52`).

### Dimensional measures — protected group; org gates in the handlers

Mount: `router.go:724` → `mountDimensions` (`services/admin/handlers/router_dimensions.go:7-14`).
Gate helper: `dimensionalScope` (`dimensions_handlers.go:125`) → `requireOrgRead` with the
per-route permission.

| Operation | Registration | Grant | Spec | Dashboard client | Dashboard caller | Test evidence |
|---|---|---|---|---|---|---|
| GET `/api/admin/meters` | router_dimensions.go:7 → `DimensionalMetersList()` :181 | `PermAnalyticsRead` :187 | `listDimensionalMeters` yaml:4403 | **none** | — | dimensions_handlers_test.go:242, :269 |
| POST `/api/admin/meters` | router_dimensions.go:8 → `DimensionalMetersRegister()` :143 | `PermBudgetsManage` :149 | `registerDimensionalMeter` yaml:4414 | **none** | — | dimensions_handlers_test.go:44, :243, :282-294 |
| POST `/api/admin/dimensions/observations` | router_dimensions.go:9 → `DimensionalObservationsIngest()` :214 | `PermBudgetsManage` :220 | `ingestDimensionalObservations` yaml:4484 | **none** | — | dimensions_handlers_test.go:269 |
| POST `/api/admin/dimensions/import/csv` | router_dimensions.go:10 → `DimensionalCSVImport()` | `PermBudgetsManage` (`dimensional_csv_http.go:94`) | `importDimensionalObservationsCSV` yaml:4434 | **none** | — | dimensional_csv_http_test.go, dimensional_csv_openapi_test.go |
| GET `/api/admin/dimensions/components` | router_dimensions.go:11 → `DimensionalComponentsQuery()` :365 | `PermAnalyticsRead` :371 | `queryDimensionalComponents` yaml:4506 | `api/dimensions.ts:93` | `pages/CostDashboard.tsx:19,59` (DimensionalComponents) | dimensions_handlers_test.go:305 |
| GET `/api/admin/dimensions/report` | router_dimensions.go:12 → `dimensionalReport` (`dimensional_report.go:18`) | `PermAnalyticsRead` :23 | `queryDimensionalReport` yaml:4527 | `api/dimensionalReport.ts:86 fetchDimensionalReport` | `pages/budgets/DimensionalReportSection.tsx:3`; CostDashboard :20/:60 | dimensional_report_test.go, dimensional_report_mounted_int_test.go |
| GET `/api/admin/dimensions/report-presets` | router_dimensions.go:13 → `dimensionalReportPreset` (`dimensional_reports.go:45`) | **store-layer** — `authorizeDimensionalReport` (`pkg/adminstore/dimensional_reports.go:114-127`): root or `PermAnalyticsRead` on the org, else 404-as-`ErrNotFound` | `runDimensionalReport` yaml:4597 | `api/dimensions.ts:112` | CostDashboard (SavedDimensionalReport) | dimensional_reports_test.go, dimensional_reports_int_test.go:182 |
| PUT `/api/admin/dimensions/report-presets` | router_dimensions.go:14 → same handler, PUT branch :65-67 | same store-layer authorization (`pkg/adminstore/dimensional_reports.go:69-79`) | `saveDimensionalReport` yaml:4626 | `api/dimensions.ts:107` | CostDashboard | dimensional_reports_int_test.go:182 |

Note the asymmetry: the report-preset pair is authorized in the store
(`authorizeDimensionalReport`), not by a handler-level `requireOrgRead`; the mounted negative
test (`TestMountedSavedDimensionalReportRootDemotedBeforeSnapshot`,
dimensional_reports_int_test.go:38) pins the demotion case. This is recorded as an observation,
not a defect.

### Vertical packs — root-only group (CUI-06-09 scope)

Mount: `router.go:802` → `mountOps`; verticals registered at
`services/admin/handlers/router_ops.go:35-39` inside the `MustBeRoot` group (`router.go:787`).

| Operation | Registration | Behavior | Spec | Dashboard client | Test evidence |
|---|---|---|---|---|---|
| GET `/api/organizations/{orgID}/verticals` | router_ops.go:36 → `List` | listing only | `listVerticals` yaml:3928 | **none** | vertical_handlers_test.go:19, :33, :63 |
| POST `/api/organizations/{orgID}/verticals/{vertical}` | router_ops.go:37 → `Enable` (`vertical_handlers.go:60`) | carbon → 200 `status:"experimental" enabled:false persisted:false` (:85-95); allowlisted non-carbon → 400 `not available for activation` (:104-113); unknown name → 400 invalid vertical :73 | `enableVertical` yaml:3936 | **none** | vertical_handlers_test.go:81, :110, :128, :158, :405, :451, :497 |
| DELETE `/api/organizations/{orgID}/verticals/{vertical}` | router_ops.go:38 → `Disable` (`vertical_handlers.go:117`) | **stub**: returns 200 `enabled:false` without any persistence — comment `In production this DELETEs from org_verticals table` :125 | `disableVertical` yaml:3944 | **none** | vertical_handlers_test.go:183 |

`ListMarketplace` is defined at `vertical_handlers.go:134-135` but **registered nowhere**
(only the definition and its test at vertical_handlers_test.go:523 reference it).

## Spec-vs-registration cross-check

Both directions, mechanically:

- **Registered, absent from spec: 5 of 47** — exactly the resale/reseller group
  (`router_billing.go:78-82`): `PUT|GET /api/orgs/{id}/resale-pricing` plus
  `GET /api/reseller-pricing`, `GET /api/reseller-pricing/{id}`,
  `DELETE /api/reseller-pricing/{id}`. The spec header
  (`docs/api/admin.openapi.yaml:35`) acknowledges only
  `GET|PUT /api/orgs/{id}/resale-pricing` in its "golden-tracked without a spec surface"
  list; **the reseller-pricing trio is not named there** — the gap is larger than the
  header records.
- **Spec operations without a registration: 0** — `openapi_not_registered` is empty
  repo-wide, including this family.
- **Generator footnote:** `registered_absent_from_inventory` lists 3 pairs
  (`GET /api/admin/dimensions/report`, `GET|PUT /api/admin/dimensions/report-presets`) —
  a limitation of the generator's own inventory step. All three are registered
  (`router_dimensions.go:12-14`) and present in the spec (yaml:4527/:4597/:4626 with
  operationIds), so they are inventoried here from the registration sites directly.
- Everything else in the family (42 pairs) has a spec entry with an operationId
  (table above).

## Dashboard surface summary

Of the 47 pairs:

- **32** are wired end-to-end: spec → server gate → dashboard API client → page caller
  (tables above).
- **14 have no dashboard API client at all**: the 5 resale/reseller operations, the 3
  verticals operations, meters GET/POST, observations ingest, CSV import and
  `GET /api/teams/{id}/budget`.
- **1 has a client but no page caller**: `requestTopUp` (`api/credits.ts:62`) — the top-up
  is a root-only operator action and no dashboard screen drives it.
- Dashboard nav gates (`web/dashboard/src/App.tsx`): `cost` rootOnly :89,
  `credits` anyOrg `budgets.manage` :90, `budgets` anyOrg
  `budgets.manage|agent_keys.manage|analytics.read` :120, `rates` anySession :154 —
  consistent with the server grants above, including the ungated rates-catalog read.

## Non-persistence register (CUI-06-09 anchors)

1. `Enable` carbon answers `experimental / enabled:false / persisted:false` and persists
   nothing (`vertical_handlers.go:85-95`); non-carbon verticals refuse with 400
   (:104-113).
2. `Disable` is an acknowledged stub returning 200 without deleting anything
   (`vertical_handlers.go:117-131`, comment :125) while the spec entry `disableVertical`
   (yaml:3944) presents a disable operation.
3. `ListMarketplace` exists only as an unregistered handler (`vertical_handlers.go:134`).
4. The carbon budget cap knob is environment-only: `YABANIN_CARBON_BUDGET_GRAMS`
   (`currencies_handlers.go:60`, read at :361); the store takes the limit as an injected
   parameter because no org-side carbon budget row exists
   (`pkg/adminstore/currencies_budgets.go:91-95`, `CapIDCarbonMonthly` :39,
   `carbonBudgetCap` :162-172).
5. `carbon_factors` has a schema (`migrations/0001_init.up.sql:555-567`) but **no
   product-code writer** — only test fixtures insert rows
   (`pkg/adminstore/currencies_carbon_fidelity_int_test.go:146,176,214,289,332`).

## CLI and config-operator surface

The operator CLI is `yb` (`cmd/yb/main.go` → `pkg/trcli`); the pricing family is mounted at
`pkg/trcli/root.go:53-54` and `audit` at `:41`:

| Command | Anchor | Effect |
|---|---|---|
| `yb pricing import-litellm` / `import-litellm-units` / `litellm-format` | `pkg/trcli/pricing.go:27/:115/:84` | Convert/import operator-supplied price and unit files; no default network fetch |
| `yb pricing sync` | `pkg/trcli/pricing_sync.go:26` | Match registry to a catalog file; `--apply` calls `POST /api/pricing/import?mode=apply` through the `X-Admin-Key` internal API (`pkg/trcli/adminclient.go:19-32`; sync read leg `GET /api/models` at `:179`) |
| `yb pricing pack` / `diff` / `chain` | `pkg/trcli/pricing_refpack.go:23/:67/:108` | Build/review the sealed reference pack offline |
| `yb pricing verify` | `pkg/trcli/pricing_verify.go:44` | Verify pack schema + digests offline |
| `yb pricing-sync` (day0) | `pkg/trcli/pricing_sync_day0.go:41` | Fetches the BerriAI/LiteLLM catalog URL (`:27`), 64 MiB cap :31, 2-minute timeout :36, then plans/applies |
| `yb audit [input]` | `pkg/trcli/audit.go:18` | Offline spend audit via `pkg/costsim`; pricing through `pricing.DefaultLookup` (`pkg/costsim/cost.go:18-23`), provenance via `pricing.Snapshot()` (`pkg/costsim/report.go:196`) |

Makefile operators: `pricing-refresh` (`Makefile:448`) deliberately only prints instructions and
exits 2 (no default network fetch); `pricing-pack` :452 and `pricing-verify` :456 run the pack
build/verify offline; `spend-reconcile` :206 produces the invoice-vs-ledger capture-rate report.

## CORE-REF dependency classification

Per the CUI-06 leaves every row carries CORE-REF-01..07; provenance facts at this base:

| Dependency | Class | Evidence |
|---|---|---|
| CORE-REF-04 serving flip (reference catalog is the default pricer source) | **Shipped, Core-internal** | `pkg/pricing/refserve.go:12-32` (projection rules: active+verified+in-window+input&output, fail-closed); embedded `pkg/pricing/snapshots/reference-pack-v1.json` (go:embed :33); catalog `pkg/pricing/catalogs/reference-catalog-v1.json` (version 0.1.0, digest `c786c764…`, source field records the verified Nebius record, "no third-party price corpus") |
| Non-token metering units (audio seconds, characters, images) | **Contract shipped; dataset not shipped** — operator-supplied snapshots; absent rate refuses | `pkg/pricing/units.go:8-10` ("No non-token pricing dataset is shipped. An absent rate returns ok=false"); import path `yb pricing import-litellm-units` |
| LiteLLM bundled corpus | **External upstream, import-only** — never distributed by Core | `pkg/trcli/pricing_sync_day0.go:27` (BerriAI raw URL); `pkg/trcli/pricing.go:27`; `Makefile:448` refuses a default fetch; test fixture `pkg/pricing/testdata/litellm_sample.json` |
| Carbon factors (gCO2e/1M tokens) | **Schema shipped; data+writer missing** — in-memory estimates only | `migrations/0001_init.up.sql:555`; no product writer (fixtures only); `pkg/verticals/carbon/pack.go:19` ("estimates only — not a verified emissions inventory") |
| Carbon budget limit | **Env knob only** | `currencies_handlers.go:60`, store seam `pkg/adminstore/currencies_budgets.go:91-95` |
| FX conversion | **Deliberately absent** — presentation currency only | `pkg/i18n/format.go:30-31` (I18N-11 scopes presentation, not FX); `web/dashboard/src/i18n/useOrgPresentation.ts:149,160`; `web/dashboard/src/lib/chartData.ts:150` (explicit USD suffix) |
| Measure vocabulary (unknown≠0, estimate≠exact, units never summed; provenance `catalog:<version> digest:<prefix7>`, `db:carbon_factors`) | **Shipped** | `pkg/adminstore/currencies_measure.go:1-33`, provenance constants :71 |

## F01–F14 coverage class

The audited surface is the **F07** row of
`plans/ui-delivery-20261110/UI-COVERAGE.md:295-314` (BudgetsPage, CreditsPage, RatesPage,
`pages/budgets/`, `pages/credits/`, budgets/credits/currencies/pricing/orgCaps APIs) with the
**F12** overlap on org caps and spend alerts. F01–F06/F08–F14 are out of scope for this audit
except where the same operation appears above (agent budgets under keys; dimensional reports
under cost). Every audited operation above is classified against the packet acceptance rule
(`plans/CORE.md:3090-3093`): unknown prices never become zero or savings — enforced by the
measure invariants (`pkg/adminstore/currencies_measure.go:1-33`) and the fail-closed catalog
projection (`pkg/pricing/refserve.go:12-32`).

## Residual register (ranked; each maps to one CUI-06 leaf)

1. **R1 — resale/reseller chain has no spec surface, no dashboard client and no found test
   coverage.** 5 registered root-only operations (`router_billing.go:78-82`); spec header
   acknowledges only 2 of 5 (yaml:35); grep finds no `resale-pricing|reseller-pricing`
   reference in `services/admin/handlers/*_test.go` or `pkg/adminstore/*_test.go` at this
   base. → **CUI-06-03** (spec + provenance binding) and the spec-gap half of **CUI-06-02**.
2. **R2 — verticals are honest-but-inert.** Enable persists nothing for every vertical
   (carbon experimental response :85-95, others 400 :104-113); Disable is a stub (:117-131)
   against a spec entry that promises disable; ListMarketplace unregistered (:134).
   → **CUI-06-09** (exactly its oracle: "a success acknowledgement must not imply durable
   activation").
3. **R3 — carbon cap has no persisted org-side control.** Limit arrives only from
   `YABANIN_CARBON_BUDGET_GRAMS` (:60); store seam ready
   (`currencies_budgets.go:91-95`); `carbon_factors` has no product-code writer.
   → **CUI-06-09** and **CUI-06-06** (factor provenance; the provider-order factor
   selection at `currencies_spend.go:315-317` is the recorded-inference-identity risk the
   leaf names).
4. **R4 — wallet top-up is not dashboard-operable and the single-team budget read has no
   client.** `requestTopUp` (`api/credits.ts:62`) has no page caller;
   `GET /api/teams/{id}/budget` has no client at all. → **CUI-06-02** (mutation journeys).
5. **R5 — dimensional meters/observations/CSV import are API-only.** 4 of 8 dimension
   pairs have no dashboard client, so the dashboard cannot complete a dimensional
   accounting journey from ingestion to report. → **CUI-06-04** (UI totals vs ledger).
6. **R6 — pricing import is CLI-only; export is wired.** Import has a spec entry and root
   tests but no dashboard caller (`pricing_handlers_test.go:64-120` covers modes);
   `Makefile:448` forces the operator through explicit files. → **CUI-06-03**.
7. **R7 — rates-catalog read grant asymmetry (observation).** `GET /api/rates/catalog` is
   readable by any admin session (`currencies_handlers.go:437-459`, no gate) while its
   mutations are root-only (:467, :520) and the dashboard nav exposes the page to any
   session (App.tsx:154). Recorded as an observation with an owner question below; not
   classified as a defect by this audit. → decision needed before **CUI-06-03** binds it.
8. **R8 — report-preset authorization lives in the store, not the handler**
   (`pkg/adminstore/dimensional_reports.go:114-127` vs the handler-level
   `requireOrgRead` pattern of every sibling route). Negative behavior is pinned by
   dimensional_reports_int_test.go:53. Observation; → confirm intent during
   **CUI-06-04**.

## Limits and unverified items

- **Docs-only task:** no test suites, gates or runtime reproduction were run; every behavior
  claim above is source-level at the base commit. Per the plan, this audit reuses accepted
  scope and records residuals only.
- **No test coverage claim for resale/reseller handlers:** the absence of grep hits is
  recorded as "no reference found", not as proof that no test exercises them indirectly
  (e.g. via a router sweep). Store-level behavior of `pkg/adminstore` resale functions is
  unverified.
- **`GetAgentBudget`/`DeleteAgentBudget`** line-level test anchors were verified only
  through the delegation-budget file's first tests; further coverage in
  handler_test.go/router_test.go was confirmed by file-level grep only.
- **Dashboard caller completeness** is asserted by grep over `web/dashboard/src` at this
  base; dynamically imported callers other than AgentKeysPanel.tsx:189 were not traced.
- **Web test suites** (e.g. `api/orgSettings.test.ts:118-134` covering
  reservations-mode/output-cap PUTs) were listed, not executed.
- The sibling-audit index: **no index that lists the sibling audits exists.**
  `docs/index.md` is user-facing and does not reference any `ui-*` audit; the audits
  reference each other ([ui-grant-scope-matrix.md](ui-grant-scope-matrix.md) names
  [ui-capability-matrix.md](ui-capability-matrix.md) and a `ui-surface-catalog.md` that does
  **not exist** at this base — a dangling reference in the sibling, recorded here, not
  fixed); `docs/clients/mode-contracts.md:14,71,225,304` cites the grant-scope matrix. This
  document therefore links **out** to the siblings only; an inbound link requires either a
  new index or an edit to an accepted sibling/user-facing doc (owner question Q5).

## Owner questions

1. **R1:** should the 5 resale/reseller operations gain a spec surface, or should the yaml
   header at minimum enumerate all five? Which edition owns the dashboard client?
2. **R7:** is any-admin-session readability of `GET /api/rates/catalog` intended (catalog is
   judged non-sensitive), or should it carry an org/analytics grant like its neighbors?
3. **R2/R8:** confirm that CUI-06-09 should remove or implement the `Disable` stub while
   `disableVertical` remains in the spec, and whether the store-layer report-preset
   authorization pattern should stay.
4. **R3:** is an org-side carbon budget row the intended producer dependency for the caps
   status surface, or does the env knob remain the Preview contract?
5. **Index:** where should the sibling-audit index live (a new docs page, DEVELOPMENT.md, or
   edits to the accepted sibling headers)?

## Companion documents

- [ui-capability-matrix.md](ui-capability-matrix.md) — full endpoint inventory and
  regeneration command (the derivation tool reused here).
- [ui-grant-scope-matrix.md](ui-grant-scope-matrix.md) — grants and org scope for all
  dashboard routes and the CLI/config-only groups.
- [ui-missing-actions-binding.md](ui-missing-actions-binding.md) — handler/route/spec/client
  binding for missing or partial dashboard operator actions (the `cli-pricing-sync` family
  there is the import/sync pair audited above).
