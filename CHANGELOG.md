# Changelog

Notable changes to Yabanin Core between developer previews, written for both
engineering and product readers. Each entry names the code range it covers;
release artifacts are tagged and published separately with their own evidence.

## Preview 4 (in preparation)

This candidate covers changes since Preview 1 ([v0.1.0-preview.1], source
`7b85b18`) through `3f7cb3e3` on main (merge of [#177]). It is not yet tagged.
It includes the whole Preview 2 scope documented below; the
`v0.1.0-preview.2` tag is a draft release, not a published release. The full
release notes for this version live in
[docs/release/preview-4-notes.md](docs/release/preview-4-notes.md).

### Installation, quickstart and recovery

- Quickstart readiness is deterministic and covered by regression oracles,
  with public deploy boundaries ([#96]); Core checks run standalone and the
  Compose demo was repaired ([#27]); the quickstart seeds org-admin
  membership for the root admin and encodes an empty low-balance list as
  `[]` ([#28]).
- Clean-install and reliability work ([#98]) and the Preview 2 final assembly
  with recovery, accounting and critical quality qualification ([#109]) are
  detailed in the Preview 2 section below.
- Fleet issuance checks read the decision and installation state together
  during concurrent revocation; operator Helm and migration fixes and offline
  `yb audit` streaming shipped with that candidate ([#110]).

### Gateway and clients

- Unconfigured default models were removed from the gateway's model list and
  the gateway docs clarified ([#24]).
- Cache: the TTL is frozen for the evict-guard convergence phase ([#70]);
  pricing and cache complexity debt was reduced, the Lua script engine got a
  deterministic step budget, and mcp-go moved to v1.5.0 ([#76]).
- Upstream lifecycle decomposition with pricing schema documentation ([#81]);
  the bundled token catalog review deadline is enforced ([#141]).
- The December integration candidate added the model registry with CSV
  export, a router fix, an inspector cache, policy handling and region Helm
  work ([#144]).
- Attempts gained a producer and read API, with routing flow, analytics
  reads, runtime signal detectors and view state ([#154]).
- Service program startup, a price snapshot and an origin allow-list landed,
  plus eco unit and certificate ledgers ([#163]).

### Accounting and budgets

- Budget enforcer pools are isolated and bounded: fence-holder connections
  and live-test waits ([#74]) and orphan-close pool round-trips with
  retryable timeouts ([#75]).
- Dimensional components are stored with exact decimal quantities,
  true-second instants and scoped reads ([#113]); dimensional persistence is
  qualified and web toolchain dependencies refreshed ([#133]).
- The bounded lineage leaf adds replay dedup and append-only corrections
  ([#131]).
- Estimate-only dimensional and carbon rates are exposed ([#142]).
- Report presets, spend rates and approval binding landed, and the request
  inspector keeps its recorded history correct ([#165]); usage provenance
  with billing pins and the dimensional report plan contract ([#166]).
- The wallet row lock and the grace floor are pinned in tests, and a ledger
  fixture was corrected ([#172]).
- Rollup invalidation on purge, usage-provenance follow-ups and an indexed
  component window ([#177]).

### Security and history

- The commit-secrets gate was restored with reviewed gitleaks allowlists
  ([#72]).
- The request journey explorer shows recorded evidence and routing-decision
  surfaces ([#83]).
- Helm is hardened: ServiceAccount binding, a Secret validation migration and
  chart contract tests ([#134]).
- Guard packs and MCP credential administration shipped with the December
  candidates ([#152]); scoped service checks, analytics reads and views, and
  calculation methods with emission-factor packs ([#155]).
- A locked membership reader re-checks authorization inside the transaction
  ([#167]).

### Dashboard

- The dashboard UI ships with the quickstart stand ([#22]); the original Host
  header is forwarded through the dashboard proxy ([#23]); demo UX fixes
  cover the team picker, the stale-organization fallback and spend-alert 404
  responses ([#26]).
- A configuration routing-map visualizer renders the routing topology ([#77]).
- Split OpenAPI descriptions are quoted and a string-field guard added for
  the admin API ([#135]).

### Schema and migrations

- The migration set was squashed into a single baseline:
  `migrations/0001_init.up.sql` and `migrations/0001_init.down.sql` carry the
  whole schema and seed set, and a fresh install applies that one migration
  ([#168]); see Compatibility and upgrade notes below.
- Migration citations now use durable object names instead of
  numbered-migration references ([#169]), and the unreachable pre-baseline
  schema probes in credits/budget and in the log consumer were retired
  ([#170], [#171]).

### Documentation

- Client integration-mode audits, credential-surface ownership maps,
  deployment and credential-mode contracts, and a compatibility matrix
  ([#52], [#56], [#60], [#64]).
- Visualizer field, provenance, units/identity/coverage/retention and
  producer-gap matrices ([#50], [#55], [#59], [#65]).
- Admin UI capability matrix, dashboard grant/scope matrix,
  missing-operator-action bindings and the workflow-acceptance freeze
  ([#48], [#53], [#58], [#66]).
- Migration docs describe fresh installs and clean-head view provisioning
  ([#143]); the internal fleet setup section was removed from the public
  client guide ([#25]); the Discord server is linked from the README ([#164]).

### Release tooling and quality

- Changed-function complexity gates for Go and TypeScript with review
  receipts, debt ledgers and negative fixtures ([#49], [#51], [#54], [#57],
  [#61], [#63], [#69], [#71]).
- CI hardening on the self-hosted runner: lint pin, hermetic tests and a
  codecov guard ([#67], [#68]); dependency-bot fast path and a coverage
  block-hit union ([#136]); self-selector gate split ([#132]); gate commit
  dates normalized to UTC ([#112]); source comments keep contracts and drop
  task history ([#146]).
- Go toolchain bumped to 1.27.4 for the GO-2026-6859 advisory ([#62]); this
  source pins `go 1.27.5` in `go.mod`.
- Production decompositions to the complexity policy and comment tooling
  ([#78], [#79], [#80]); critical-go rescoped to available infrastructure
  ([#73]); dependency and CI freshness ([#29]).

### Known issues

- **Full-load qualification remains deferred.** Load preflight, dry-run and
  canary passed; the 1000-VU execute with three-way accounting
  reconciliation did not complete on the current self-hosted runner, and a
  control run isolated the cause to host capacity. Thresholds are unchanged.
- **Temporary quality-gate exception is still active.** The critical-go
  seed-replay verdict runs with an explicit override bound to its recorded
  base (`CRITICAL_SEED_BLOCK_OVERRIDE_BASE`, propagated in CI); every other
  check remains strict.
- **Dashboard npm package legal notices do not accompany the built output.**
  The nginx stage ships `dist/` only; `release_evidence.py verify` records
  this as a pending gap, and closing it requires a product change.
- UI acceptance is desktop-only; narrower mobile viewports are unverified.
- The `v0.1.0-preview.2` tag is a draft release, not a published release.

### Compatibility and upgrade notes

- **Clean install only — there is no in-place upgrade path from
  v0.1.0-preview.1 (or any earlier build).** On 2026-12-25–26 the migration
  set was squashed into a single baseline, `migrations/0001_init.up.sql` and
  `migrations/0001_init.down.sql` ([#168]); probes for pre-baseline schema
  states were retired ([#169], [#170], [#171]). The shipped set contains
  exactly one up/down pair: a fresh install applies the whole schema and
  seed set in that single migration, and no upgrade path from any earlier
  migration numbering is shipped or supported. A database initialized by
  Preview 1 cannot be migrated by this release.
- The documented paths are a **new installation**
  ([quickstart](docs/quickstart.md),
  [on-prem install guide](docs/onprem/install-guide.md)) and **restore from
  a verified backup** ([backup/restore rehearsal](docs/runbooks/backup-restore-rehearsal.md),
  [on-prem upgrade runbook](docs/runbooks/onprem-upgrade.md)). Reverting only
  an image does not reverse a migration; database recovery is by restore
  from backup, not by reversing migrations. The baseline ships a matching
  `0001_init.down.sql` for the migration runner's down direction, and future
  schema changes take number `0002` onward.

## Preview 2 (in preparation)

> Preview 2's scope is included in [Preview 4](#preview-4-in-preparation)
> below; the `v0.1.0-preview.2` tag is a draft release, not a published
> release.

This candidate includes changes since Preview 1 ([v0.1.0-preview.1], source
`7b85b18`) through `fe5fef4` on main. The initial installation and recovery
work landed in [#98] and [#109]. Subsequent changes include:

- `yb audit` streams offline input. Helm uses the chart's service account and
  passes the database configuration to the migration init container.
- Fleet issuance checks read the decision and installation state together
  during concurrent revocation.
- Migration 0035 adds storage for dimensional components with exact decimal
  quantities and scoped reads.
- Core accepts commits with or without a `Signed-off-by` trailer and checks
  recorded provenance against Git.

Preview 2 is the **dependable installation and first request** milestone:
install Core cleanly, connect a provider, send a request, inspect what was
actually recorded, and recover the installation.

### Installation and first run

- One-command clean install: the Docker Compose quickstart starts PostgreSQL,
  Redis, the gateway and a mock provider, with no implicit paid-model traffic.
  An optional showcase stand generates demo traffic with a console to inspect
  it.
- A guided onboarding wizard in the dashboard walks an operator from provider
  configuration and model selection through the first request, shows the
  recorded evidence of that request, and sets up the first team budget.
- Clean-install scope: this preview provides no upgrade path from Preview 1 and
  no rollback procedure.

### Gateway and request handling

- OpenAI-compatible endpoint surface: chat, completions, embeddings, batch,
  images and effort parameters, with SSE streaming passthrough.
- Deterministic retries with exactly-once accounting and cancellation; retry
  attribution is recorded per attempt (`retry_count=0` is bound to the first
  attempt).
- Retry scheduling honors upstream `Retry-After` headers, including hints
  observed on streams.
- Streaming robustness repairs: no torn SSE frames on client cancellation, the
  idle-reader watchdog fires exactly once, and timeout-writer header/flush
  races are fixed.

### Authorization and tenancy

- Revoked or cross-tenant access produces no forbidden effect; tenant
  isolation and revocation are enforced by dedicated oracles and verified by a
  live two-tenant browser journey.
- Dual-form authorization (API key and session) with a consistent deny
  identity for SSE refusals.
- Tool policies are enforced on tool-invoking requests (ToolGate), including
  per-choice declarations and policy revocation.
- Unknown-model requests under a reject policy return a clean 404, are logged
  with the verbatim error, and create no billing side effects.

### Accounting and budgets

- Fixed accounting event loss under burst load: the publisher backlog was
  enlarged and made observable; re-qualification recorded zero dropped
  `request_logs` rows.
- Every completed paid request yields exactly one settlement intent; wallet,
  team spend and ledger entries reconcile exactly, with crash-recovery and
  settlement-fencing coverage, including interrupted streams.
- Token/cost budget hardening: provider outages surface under a single
  sentinel cause and the budget enforcer pool is isolated.
- Schema additions (migrations 0028–0034): request invocations and their
  contract, tool-fact invocations, session organization scope, and grant-row
  identity for request payloads.

### Request journey and dashboard

- Request ids are wired end to end; the request explorer shows what was
  actually recorded, and missing journey stages are shown as missing rather
  than reconstructed from current configuration.
- Cache-hit requests now appear in history.
- Dashboard: routing topology view, edge window, request inspector with
  pinning, pagination and a responsive request window; navigation keeps the
  selected organization and scope, covered by a dedicated org-presentation
  browser journey.
- Request export and request-detail row identity hardened.

### Recovery

- The earlier installation milestone verified same-version backup and restore:
  request chain, wallet, teams and row census all match after restore.
- Restore refuses to run against a populated target; the refusal itself is
  tested, not just the happy path.
- Disaster-recovery proof suite and local qualification snapshot targets for
  operators.

### Security and release engineering

- Release evidence pipeline: OCI build receipts, SPDX SBOM generation with
  pinned tooling, delivered-set and offline-verification gates, NOTICE
  mirroring, upstream license fixtures, and a public
  [release-evidence guide](docs/release-evidence.md).
- The mock-provider image ships complete Alpine package notices and a
  verifiable source companion.
- The SAML advisory GO-2026-6909 was re-reviewed against the pinned dependency
  (both upstream fixes present) and the scanner binding refreshed; no new
  waivers were introduced.
- Static-analysis campaign across the gateway closed 65 open lint/security
  findings to zero.

### SDKs and documentation

- Go, Node and Python SDKs updated; the Python SDK builds as an installable
  wheel with pinned build tooling and Apache-2.0 license and notice hygiene.
- English documentation and quickstart updated; docs-site build and language
  gates run in CI.

### Known limitations

- **Full-load qualification deferred to Preview 3.** Load preflight, dry-run
  and canary passed; the 1000-VU execute with three-way accounting
  reconciliation did not complete on the current self-hosted runner. A control
  run of the previously passing build reproduces the same latency crossing,
  isolating the cause to host capacity, not a product regression. Thresholds
  are unchanged.
- **Temporary quality-gate exception.** The critical-go seed-replay verdict
  runs with an explicit override bound to the Preview 2 task base
  (`CRITICAL_SEED_BLOCK_OVERRIDE_BASE`); every other check remains strict. The
  override and its CI propagation are removed in Preview 3.
- UI acceptance is desktop-only; narrower mobile viewports are unverified.
- Clean install only: no Preview 1 migration or rollback.

### Verification of the earlier installation milestone

The following results cover the tree merged at `6c8156f` in [#109].

- Full local quality profile: **PASS, all 29 gates** on the merged tree
  (manifest `20261124T010850Z-19a6863b`), covering race-enabled Go tests,
  routing, guards, journey, dashboard, policy, complexity and security gates.
- Required PR checks **SUCCESS** (run
  [45310635305](https://github.com/yabaninai/yabanin-core/actions/runs/45310635305));
  post-merge main CI **SUCCESS** (run
  [45320263186](https://github.com/yabaninai/yabanin-core/actions/runs/45320263186)),
  including race tests, security and critical-go on the merge commit.
- Desktop clean-install / first-request / backup-restore drill **PASS** on the
  exact merged tree, with populated-target refusal and zero leftover
  containers after teardown.

### Looking ahead: Preview 3

- Complete the deferred full-load execute with independent accounting
  reconciliation on suitable runner capacity.
- Replace the temporary seed-block handling with a reviewed acceptance design;
  continue the recorded coverage and complexity follow-ups.
- Daily-operation scope: identities, credentials and grants; model routing and
  policy; pricing, credits and budgets; multidimensional accounting.

## Preview 1 — v0.1.0-preview.1 (2026-11-09)

Initial developer preview for Linux amd64. See the
[release notes](https://github.com/yabaninai/yabanin-core/releases/tag/v0.1.0-preview.1).

[#22]: https://github.com/yabaninai/yabanin-core/pull/22
[#23]: https://github.com/yabaninai/yabanin-core/pull/23
[#24]: https://github.com/yabaninai/yabanin-core/pull/24
[#25]: https://github.com/yabaninai/yabanin-core/pull/25
[#26]: https://github.com/yabaninai/yabanin-core/pull/26
[#27]: https://github.com/yabaninai/yabanin-core/pull/27
[#28]: https://github.com/yabaninai/yabanin-core/pull/28
[#29]: https://github.com/yabaninai/yabanin-core/pull/29
[#48]: https://github.com/yabaninai/yabanin-core/pull/48
[#49]: https://github.com/yabaninai/yabanin-core/pull/49
[#50]: https://github.com/yabaninai/yabanin-core/pull/50
[#51]: https://github.com/yabaninai/yabanin-core/pull/51
[#52]: https://github.com/yabaninai/yabanin-core/pull/52
[#53]: https://github.com/yabaninai/yabanin-core/pull/53
[#54]: https://github.com/yabaninai/yabanin-core/pull/54
[#55]: https://github.com/yabaninai/yabanin-core/pull/55
[#56]: https://github.com/yabaninai/yabanin-core/pull/56
[#57]: https://github.com/yabaninai/yabanin-core/pull/57
[#58]: https://github.com/yabaninai/yabanin-core/pull/58
[#59]: https://github.com/yabaninai/yabanin-core/pull/59
[#60]: https://github.com/yabaninai/yabanin-core/pull/60
[#61]: https://github.com/yabaninai/yabanin-core/pull/61
[#62]: https://github.com/yabaninai/yabanin-core/pull/62
[#63]: https://github.com/yabaninai/yabanin-core/pull/63
[#64]: https://github.com/yabaninai/yabanin-core/pull/64
[#65]: https://github.com/yabaninai/yabanin-core/pull/65
[#66]: https://github.com/yabaninai/yabanin-core/pull/66
[#67]: https://github.com/yabaninai/yabanin-core/pull/67
[#68]: https://github.com/yabaninai/yabanin-core/pull/68
[#69]: https://github.com/yabaninai/yabanin-core/pull/69
[#70]: https://github.com/yabaninai/yabanin-core/pull/70
[#71]: https://github.com/yabaninai/yabanin-core/pull/71
[#72]: https://github.com/yabaninai/yabanin-core/pull/72
[#73]: https://github.com/yabaninai/yabanin-core/pull/73
[#74]: https://github.com/yabaninai/yabanin-core/pull/74
[#75]: https://github.com/yabaninai/yabanin-core/pull/75
[#76]: https://github.com/yabaninai/yabanin-core/pull/76
[#77]: https://github.com/yabaninai/yabanin-core/pull/77
[#78]: https://github.com/yabaninai/yabanin-core/pull/78
[#79]: https://github.com/yabaninai/yabanin-core/pull/79
[#80]: https://github.com/yabaninai/yabanin-core/pull/80
[#81]: https://github.com/yabaninai/yabanin-core/pull/81
[#83]: https://github.com/yabaninai/yabanin-core/pull/83
[#96]: https://github.com/yabaninai/yabanin-core/pull/96
[#98]: https://github.com/yabaninai/yabanin-core/pull/98
[#109]: https://github.com/yabaninai/yabanin-core/pull/109
[#110]: https://github.com/yabaninai/yabanin-core/pull/110
[#112]: https://github.com/yabaninai/yabanin-core/pull/112
[#113]: https://github.com/yabaninai/yabanin-core/pull/113
[#131]: https://github.com/yabaninai/yabanin-core/pull/131
[#132]: https://github.com/yabaninai/yabanin-core/pull/132
[#133]: https://github.com/yabaninai/yabanin-core/pull/133
[#134]: https://github.com/yabaninai/yabanin-core/pull/134
[#135]: https://github.com/yabaninai/yabanin-core/pull/135
[#136]: https://github.com/yabaninai/yabanin-core/pull/136
[#141]: https://github.com/yabaninai/yabanin-core/pull/141
[#142]: https://github.com/yabaninai/yabanin-core/pull/142
[#143]: https://github.com/yabaninai/yabanin-core/pull/143
[#144]: https://github.com/yabaninai/yabanin-core/pull/144
[#146]: https://github.com/yabaninai/yabanin-core/pull/146
[#152]: https://github.com/yabaninai/yabanin-core/pull/152
[#154]: https://github.com/yabaninai/yabanin-core/pull/154
[#155]: https://github.com/yabaninai/yabanin-core/pull/155
[#163]: https://github.com/yabaninai/yabanin-core/pull/163
[#164]: https://github.com/yabaninai/yabanin-core/pull/164
[#165]: https://github.com/yabaninai/yabanin-core/pull/165
[#166]: https://github.com/yabaninai/yabanin-core/pull/166
[#167]: https://github.com/yabaninai/yabanin-core/pull/167
[#168]: https://github.com/yabaninai/yabanin-core/pull/168
[#169]: https://github.com/yabaninai/yabanin-core/pull/169
[#170]: https://github.com/yabaninai/yabanin-core/pull/170
[#171]: https://github.com/yabaninai/yabanin-core/pull/171
[#172]: https://github.com/yabaninai/yabanin-core/pull/172
[#177]: https://github.com/yabaninai/yabanin-core/pull/177
[v0.1.0-preview.1]: https://github.com/yabaninai/yabanin-core/releases/tag/v0.1.0-preview.1
