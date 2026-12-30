# Yabanin Core v0.1.0-preview.4 — release notes (draft)

Status: prepared for **v0.1.0-preview.4**. Source: commit `3f7cb3e3` on main
(merge of PR #177). Not yet tagged. Delta base: the last published release
[v0.1.0-preview.1](https://github.com/yabaninai/yabanin-core/releases/tag/v0.1.0-preview.1)
(commit `7b85b18`). The `v0.1.0-preview.2` tag and its draft release are not
used; their scope is included in this release. Every release artifact is
tagged and published separately with its own evidence, as described in the
[release-evidence guide](../release-evidence.md).

PENDING AT RELEASE: publication date and release URL — fill in when the
release is published.

## What's new

### Installation, quickstart and recovery

- Quickstart readiness is deterministic and covered by regression oracles,
  with public deploy boundaries (PR #96); Core checks run standalone and the
  Compose demo was repaired (PR #27); the quickstart seeds org-admin
  membership for the root admin and encodes an empty low-balance list as
  a JSON array (PR #28).
- Clean-install and reliability work (PR #98) and the Preview 2 final
  assembly with recovery, accounting and critical quality qualification
  (PR #109).
- Fleet issuance checks read the decision and installation state together
  during concurrent revocation; operator Helm and migration fixes and
  offline `yb audit` streaming shipped with that candidate (PR #110).

### Gateway and clients

- Unconfigured default models were removed from the gateway's model list and
  the gateway docs clarified (PR #24).
- Cache: the TTL is frozen for the evict-guard convergence phase (PR #70);
  pricing and cache complexity debt was reduced, the Lua script engine got a
  deterministic step budget, and the MCP client library moved to v1.5.0
  (PR #76).
- Upstream lifecycle decomposition with pricing schema documentation (PR #81);
  the bundled token catalog review deadline is enforced (PR #141).
- The December integration candidate added the model registry with CSV
  export, a router fix, an inspector cache, policy handling and region Helm
  work (PR #144).
- Attempts gained a producer and read API, with routing flow, analytics
  reads, runtime signal detectors and view state (PR #154).
- Service program startup, a price snapshot and an origin allow-list landed,
  plus eco unit and certificate ledgers (PR #163).

### Accounting and budgets

- Budget enforcer pools are isolated and bounded: fence-holder connections
  and live-test waits (PR #74) and orphan-close pool round-trips with
  retryable timeouts (PR #75).
- Dimensional components are stored with exact decimal quantities,
  true-second instants and scoped reads (PR #113); dimensional persistence is
  qualified and web toolchain dependencies refreshed (PR #133).
- The bounded lineage leaf adds replay dedup and append-only corrections
  (PR #131).
- Estimate-only dimensional and carbon rates are exposed (PR #142).
- Report presets, spend rates and approval binding landed, and the request
  inspector keeps its recorded history correct (PR #165); usage provenance
  with billing pins and the dimensional report plan contract (PR #166).
- The wallet row lock and the grace floor are pinned in tests, and a ledger
  fixture was corrected (PR #172).
- Rollup invalidation on purge, usage-provenance follow-ups and an indexed
  component window (PR #177).

### Security and history

- The commit-secrets gate was restored with reviewed gitleaks allowlists
  (PR #72).
- The request journey explorer shows recorded evidence and routing-decision
  surfaces (PR #83).
- Helm is hardened: ServiceAccount binding, a Secret validation migration and
  chart contract tests (PR #134).
- Guard packs and MCP credential administration shipped with the December
  candidates (PR #152); scoped service checks, analytics reads and views, and
  calculation methods with emission-factor packs (PR #155).
- A locked membership reader re-checks authorization inside the transaction
  (PR #167).

### Dashboard

- The dashboard UI ships with the quickstart stand (PR #22); the original
  Host header is forwarded through the dashboard proxy (PR #23); demo UX
  fixes cover the team picker, the stale-organization fallback and
  spend-alert 404 responses (PR #26).
- A configuration routing-map visualizer renders the routing topology
  (PR #77).
- Split OpenAPI descriptions are quoted and a string-field guard added for
  the admin API (PR #135).

### Schema and migrations

- The migration set was squashed into a single baseline: a fresh install
  applies the whole schema and seed set in one migration (PR #168); see
  Compatibility and upgrade notes.
- Migration citations use durable object names instead of numbered-migration
  references (PR #169), and unreachable pre-baseline schema probes in
  credits/budget and in the log consumer were retired (PR #170, PR #171).

### Documentation

- Client integration-mode audits, credential-surface ownership maps,
  deployment and credential-mode contracts, and a compatibility matrix
  (PR #52, PR #56, PR #60, PR #64).
- Visualizer field, provenance, units/identity/coverage/retention and
  producer-gap matrices (PR #50, PR #55, PR #59, PR #65).
- Admin UI capability matrix, dashboard grant/scope matrix,
  missing-operator-action bindings and the workflow-acceptance freeze
  (PR #48, PR #53, PR #58, PR #66).
- Migration docs describe fresh installs and clean-head view provisioning
  (PR #143); the internal fleet setup section was removed from the public
  client guide (PR #25); the Discord server is linked from the README
  (PR #164).

### Release tooling and quality

- Changed-function complexity gates for Go and TypeScript with review
  receipts, debt ledgers and negative fixtures (PR #49, PR #51, PR #54,
  PR #57, PR #61, PR #63, PR #69, PR #71).
- CI hardening on the self-hosted runner: lint pin, hermetic tests and a
  codecov guard (PR #67, PR #68); dependency-bot fast path and a coverage
  block-hit union (PR #136); self-selector gate split (PR #132); gate commit
  dates normalized to UTC (PR #112); source comments keep contracts and drop
  task history (PR #146).
- Go toolchain bumped to 1.27.4 for the GO-2026-6859 advisory (PR #62); this
  source pins `go 1.27.5` in `go.mod`.
- Production decompositions to the complexity policy and comment tooling
  (PR #78, PR #79, PR #80); critical-go rescoped to available infrastructure
  (PR #73); dependency and CI freshness (PR #29).

## Compatibility and upgrade notes

- **Clean install only — there is no in-place upgrade path from
  v0.1.0-preview.1 (or any earlier build).** The migration set was squashed
  into a single baseline, `migrations/0001_init.up.sql` and
  `migrations/0001_init.down.sql` (PR #168, merged 2026-12-25/26); probes for
  pre-baseline schema states were retired (PR #169, PR #170, PR #171). The
  shipped set contains exactly one up/down pair: a fresh install applies the
  whole schema and seed set in that single migration, and no upgrade path
  from any earlier migration numbering is shipped or supported. A database
  initialized by Preview 1 cannot be migrated by this release.
- The documented paths are a **new installation** (the
  [quickstart](../quickstart.md) and the
  [on-prem install guide](../onprem/install-guide.md)) and **restore from a
  verified backup** (the
  [backup/restore rehearsal](../runbooks/backup-restore-rehearsal.md) and the
  [on-prem upgrade runbook](../runbooks/onprem-upgrade.md)). Reverting only
  an image does not reverse a migration; database recovery is by restore
  from backup, not by reversing migrations. The baseline ships a matching
  `0001_init.down.sql` for the migration runner's down direction, and future
  schema changes take number `0002` onward.
- Toolchain pins for this source: Go `1.27.5` (`go.mod`) and Node `22` (CI
  workflows).
- The quickstart explicitly does not provide a supported upgrade or downgrade
  between arbitrary preview schemas; see its "Before deploying to
  production" section.

## Known issues

- **Full-load qualification remains deferred.** Load preflight, dry-run and
  canary passed; the 1000-VU execute with three-way accounting
  reconciliation did not complete on the current self-hosted runner, and a
  control run isolated the cause to host capacity. Thresholds are unchanged.
- **Temporary quality-gate exception is still active.** The critical-go
  seed-replay verdict runs with an explicit override bound to its recorded
  base (`CRITICAL_SEED_BLOCK_OVERRIDE_BASE`, propagated in CI); every other
  check remains strict.
- **Dashboard npm package legal notices do not accompany the built output.**
  The nginx stage ships the built dashboard assets only;
  `release_evidence.py verify` records this as a pending gap, and closing it
  requires a product change.
- UI acceptance is desktop-only; narrower mobile viewports are unverified.
- The `v0.1.0-preview.2` tag is a draft release, not a published release.

## Checksums — pending at release

PENDING AT RELEASE: paste the final `SHA256SUMS-FULL` contents here (binary
set, packs and notice materials, as produced under `dist/release/` by the
release-artifacts pipeline) once the final artifact set is built.

## Signature verification — pending at release

PENDING AT RELEASE: the verification command and trusted-public-key guidance
are completed when the release signing key and signature sidecars exist.
Consumers obtain the public key out-of-band, never from the archive itself.
If the artifact set ships unsigned, the text of
`UNSIGNED-RELEASE-DISCLOSURE.md` produced by the release-artifacts pipeline
must be included verbatim in these notes, per that pipeline's
unsigned-release requirement.
