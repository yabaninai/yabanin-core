# PostgreSQL migrations

Yabanin uses `golang-migrate` and embeds its SQL migrations in the application.
The unified `yabanin migrate` command and the standalone `yabanin-migrate`
executable call the same [migration runner](../pkg/migrate/migrate.go).
Run the binary built from the release you intend to deploy: changing SQL files
beside an existing binary does not change its embedded migration set.

## Current schema and numbering

- Current embedded head: **0045** (`dimensional_report_indexes`). A successful
  migration to this head records `version = 45` and `dirty = false`.
- Next available migration number: **0046**.
- The shipped set contains **44 up/down pairs**: `0001` through `0022`, then
  `0024` through `0045`. Version **0023 is permanently reserved and unused**;
  do not create a replacement file for it or renumber later migrations.
- Files use the format `NNNN_name.up.sql` and `NNNN_name.down.sql`, with a
  four-digit version and a lowercase descriptive name. Each version has exactly
  one matching pair.
- [This directory](.) is the readable source copy. The same SQL files must be
  byte-identical in [the embedded directory](../pkg/migrate/migrations).
  `TestEmbeddedMigrationsInSyncWithRoot` checks both file membership and bytes;
  the numbering tests check pairs, uniqueness, the reserved gap and this README.

`0001_init` is a consolidated schema and seed-data baseline. A fresh database
runs that baseline **and every later shipped up migration**. Historical comments
about a baseline-only installation do not describe the current runner's
`m.Up()` behavior. The baseline does not replace an upgrade plan for an arbitrary
older installation.

Its seed data carries no `models_registry` rows: a fresh install lists only the
models an operator configures. No shipped up migration adds or deletes registry
rows, so existing installations keep theirs.

The later additions include:

| Versions | Schema changes |
| --- | --- |
| `0016`–`0017` | MCP credential-mode configuration and encrypted PKCE verifier storage |
| `0018` | Durable approval-operation state |
| `0019` | Deployment-wide active rates-catalog state and provenance |
| `0020` | Allowed actions on MCP grants |
| `0021` | Durable security-event documents |
| `0022` | Inventory asset records |
| `0024` | Fleet installation registry |
| `0025` | Organization classification taxonomies |
| `0026` | Row-level security for security-event documents |
| `0027` | Security inbox incidents |
| `0028` | Per-invocation accounting identity: request admissions, terminal facts, invocation-keyed settlement and credit dedupe (expand) |
| `0029` | Removal of the superseded settlement charge key and global credit usage index (contract of `0028`) |
| `0030` | Per-invocation identity for retained tool facts: `invocation_id` on `tool_calls`/`tool_call_invocations` with partial unique arbiters (legacy rows keep NULL) |
| `0031` | Row-identity binding for one-request payload grants: nullable `request_row_key` on `request_payload_grants`, bound at issuance, no backfill |
| `0032` | Tenant-safe session attribution (expand): org-scoped registry conflict target `UNIQUE (org_id, client_session)` on `sessions` |
| `0033` | Removal of the superseded bare `client_session` conflict target (contract of `0032`) |
| `0034` | Durable policy-decision identity: `invocation_id` on `policy_decisions` (legacy rows stay `''`, bound probes never match them) |
| `0035` | Per-request dimensional cost-component storage (expand): org-scoped `dimensional_components` rows keyed by `(org_id, tenant_id, event_id, component_id)` with exact decimal text and (numeric true-second, integer fraction) instants — exact roundtrip and chronologically monotonic ordering for every contract-valid instant, wrap-corrected where bigint Unix seconds would alias (timestamptz would truncate sub-microsecond times); `request_logs` untouched |
| `0036` | Lineage storage + lookup (expand): additive nullable `corrects_event_id` on `dimensional_components` — the resolved predecessor event bound at admission, backfilled only for single-candidate pair-compatible legacy references (ambiguous or pair-incompatible rows stay NULL and fail closed on replay) — plus non-unique btree `idx_dimensional_components_lineage` on `(org_id, tenant_id, component_id)` serving the CM-00-03 correction-lineage gate's candidate probes; deliberately non-unique so lineage ambiguity stays detectable |
| `0037` | Dimensional meter/source registry (expand): org-scoped `dimensional_meters` rows keyed by `(org_id, meter, version)` carrying the unit, declared source and measurement boundary; FORCE RLS like `dimensional_components`; `dimensional_components` and `request_logs` untouched |
| `0038` | CSV observation identity (expand): nullable `csv_external_id` on `dimensional_components`, CSV-only bounded identity fields, and a partial unique index over `(org_id, tenant_id, meter, source_kind, source_ref, csv_external_id)`; legacy/JSON rows remain NULL |
| `0039` | Verified chat routes (expand). Existing organization models start unverified. Disabling or changing a route clears its proof. |
| `0040` | Guard pack revision and exact manifest hashes. Legacy rows start unpinned at revision zero. Switch to the built-in chain before downgrade. |
| `0041` | Sealed per-invocation attempt sets and bounded metadata rows. Apply before enabling readers/writers; no staged observations or counter backfill. Parent retention cascades atomically. Downgrade drops all attempt evidence; retire readers and writers first. |
| `0042` | Calculation methods as data (expand): org-scoped `dimensional_methods` keyed by `(org_id, method_id, version)` storing each admitted document as exact bytes with a generated SHA-256 digest; FORCE RLS like `dimensional_components`, and a trigger refuses `UPDATE` and `DELETE` of a method row except through its organization's delete cascade. Adds nullable `method_inputs` jsonb on `dimensional_components` — the observation set a method result was computed from, NULL on every other row; no backfill. Old readers retain their explicit columns. Downgrade preserves component quantities but loses documents and input bindings: stop method writers and back up both tables before rollback. |
| `0043` | Internal eco units and carbon-credit evidence (expand): two org-scoped ledgers with no foreign key into each other or into any accounting table. `eco_units` is keyed by `(org_id, unit, version)` and stores the exact decimal ratio (`co2e_quantity_text` of `co2e_unit`, always `gCO2e`, per `per_text` units), the cited `factor_id`/`factor_version` and the inherited `uncertainty_class` (`measured` or `modeled`); a trigger refuses `UPDATE` and `DELETE` except through the organization's delete cascade. `carbon_credit_certificates` is keyed by `(org_id, registry_id, serial)` and stores the vintage, an exact `quantity_text`, the `retirement_evidence_digest`, `issued_at`/`retired_at` and a `status` (`recorded`, `retired`, `expired`, `revoked`) constrained so the retirement facts exist exactly once the status leaves `recorded`; a trigger refuses `DELETE` except through the organization's delete cascade. Unit balances are not stored. Downgrade drops both ledgers and their rows: back them up before rollback. |
| `0044` | Private saved dimensional report definitions (expand): one versioned request and exact event-time window per organization and caller. FORCE RLS; no backfill or observation changes. Downgrade drops definitions only. |

`0045` adds the stored generated column `event_time_unix_i` on
`dimensional_components` — the int64 whole-second image of the stored numeric
second, NULL for seconds outside int64 — and three read indexes: organization,
tenant and meter before the carrier and fraction keys; organization and tenant
before the reverse correction identity; and organization, request correlation
ID and region for non-shadow history. `ADD COLUMN … GENERATED … STORED` always
rewrites `dimensional_components`, so the single-transaction migration holds
an ACCESS EXCLUSIVE lock for the full rewrite, the rebuild of every existing
index and the two new component indexes, and takes a share lock on
`request_logs` writes while its partial index builds. No data changes. Older
binaries keep working: they read explicit column lists and never name the new
column. A new binary must not start before 0045 is applied — it reads the
carrier in the report query and fails on `GET /api/admin/dimensions/report`
against the old schema — so run 0045 first. Downgrade drops the indexes and
then the column.

A schema object's presence does not by itself establish that a feature is
configured, enabled or exposed by a particular deployment. Consult the SQL
files for exact columns, constraints and policies.

`0037` is a schema prerequisite only: it does not expose registry API or store
operations. Its intended version-per-definition convention is not enforced as
append-only by SQL; authorized writers must enforce it. The checks constrain
version and boundary, not empty text, source validity, or unit semantics. RLS
depends on `app.current_org` and does not constrain PostgreSQL superusers or
roles with BYPASSRLS. Use a restricted role and explicit organization predicates.
Dropping this table on rollback permanently loses its registry rows; retire any
readers and writers and preserve a restorable backup before rollback. Existing
dimensional component rows are not dropped by `0037` down.

`0042` is storage only: it exposes no registration or application route. The
document grammar and its admission rules live in `pkg/dimensions`; SQL
constrains the version and the document size, nothing else, so writers must
admit a document through `ParseMethod` before storing it. A result's
`method_inputs` is written once, in the transaction that stores the result.
Only applying a method writes a row with the `dimensional_method` source kind
or a `calc:` identity, and the store refuses a delivery that claims either.
The immutability trigger covers ordinary writers' `UPDATE` and `DELETE`
only: `TRUNCATE`, and a role that can alter triggers, are not constrained by
it.

A downgrade keeps every component row, result rows included, which come back
from a re-upgrade with `method_inputs` NULL. Their `dimensional_method`
source kind still keeps them out of every method's observations, and
applying a method again to observations whose earlier result survived is
refused: the surviving row lost the binding a replay would have to verify.

`0043` is storage only: it exposes no registration, balance, recording or
lifecycle route. SQL constrains the unit, the status, the digest shape and
the pairing of the retirement facts with the status; the decimal texts, the
vintage, the instants and the uncertainty class are admitted by the store
through `pkg/dimensions` before any statement runs. A unit's class is the
class of the emission-factor version it cites — the store assigns it at
registration from an admitted pack, and nothing updates the row afterwards.
A unit balance is derived by a read over the recorded emission results of
one organization and tenant and is never stored, so the table holds no
balance a write could move. Recording a certificate verifies nothing: the
status `recorded` means only that the organization wrote the record, no
registry is consulted, and no emission total changes when a row lands. The
immutability and no-delete triggers cover ordinary writers' `UPDATE` and
`DELETE` only: `TRUNCATE`, and a role that can alter triggers, are not
constrained by them.

## Before applying migrations

1. Identify the database, application release and existing migration history.
   Use the same PostgreSQL target and region configuration as the intended
   deployment. Do not point a rehearsal at a production database.
2. Take a verified backup, retain the encryption keys needed to read its data,
   and rehearse restoration into a separate database. See the
   [backup and restore rehearsal](../docs/runbooks/backup-restore-rehearsal.md).
3. Review every pending up migration and application compatibility. Coordinate
   writers and schema-changing jobs through your deployment procedure; a schema
   migration is not a promise of zero-downtime application compatibility.
4. Use a migration role with the required DDL and extension privileges, separate
   from a least-privileged runtime role. The baseline creates the `vector`
   extension, so the PostgreSQL server must provide pgvector. The integration
   fixtures exercise PostgreSQL 16 with pgvector; do not infer support for every
   PostgreSQL version from the SQL filenames.

**Connection security:** migration SQL uses the configured pgx connection,
including its connection-string and environment TLS settings and certificate
verification. Configure `sslmode=verify-full` and a trusted CA when you require
authenticated TLS; the runner does not upgrade an explicitly insecure setting.
Percent-encode spaces in URI option values as `%20`, or use a keyword DSN.
Hostless PostgreSQL URIs and Unix-socket directory hosts, including fallback
hosts, are rejected before the migration pool is created; use an explicit TCP
host and port.

`Run` and `Down` pin the migration search path and version ledger to `public`,
overriding a custom startup search path. Alternate-schema migrations are not
supported. The migration session uses the login role (`SET ROLE NONE`) and the
requested `app.region`; it does not inherit a role override from the connection
string. A failed or cancelled operation returns an error, and its connection is
discarded before another operation can reuse the pool.

## Inspect and apply

The following commands assume the selected release's executable is in the
current directory and PostgreSQL client tools are installed. Set
`YABANIN_PG_URI` and `YABANIN_REGION` through your deployment's configuration or
secret mechanism; the placeholders below intentionally have no default target.

```bash
: "${YABANIN_PG_URI:?Set the intended PostgreSQL connection URI}"
: "${YABANIN_REGION:?Set the deployment region}"
export YABANIN_PG_URI YABANIN_REGION

# Read-only: determine whether this database has a migration ledger.
psql "$YABANIN_PG_URI" -X -v ON_ERROR_STOP=1 \
  -c "SELECT to_regclass('public.schema_migrations') AS migration_ledger;"
```

If the ledger exists, inspect it before changing the database:

```bash
psql "$YABANIN_PG_URI" -X -v ON_ERROR_STOP=1 \
  -c 'SELECT version, dirty FROM public.schema_migrations;'
```

An absent ledger does not prove an empty database. If application tables already
exist without a ledger, investigate their origin rather than applying the
baseline over them. For a fresh database or a verified compatible upgrade:

```bash
./yabanin migrate

# Confirm the expected release head and a clean ledger after success.
psql "$YABANIN_PG_URI" -X -v ON_ERROR_STOP=1 \
  -c 'SELECT version, dirty FROM public.schema_migrations;'
```

Alternatively, `./yabanin-migrate` uses the same embedded runner. The standalone
command also accepts `YABANIN_PG_URI_FILE` when `YABANIN_PG_URI` is unset. Do not
run both commands as separate deployment steps. At a clean current head, neither
command replays numbered migrations. Both still provision the beta metrics views;
an error during that step makes the command fail.

The ledger stores the current version and dirty flag; it is not an append-only
history of all SQL files applied. The runner's logged `applied` value counts
ledger rows, so it must not be interpreted as the number of newly executed SQL
files. Verify the reported version and ledger state instead.

## Fresh installations and compatible upgrades

| Starting state | Expected handling |
| --- | --- |
| Empty database, no migration ledger | Apply baseline `0001` and all subsequent shipped up migrations; finish at the current embedded head with a clean ledger. |
| Clean version 1 created from this consolidated baseline | Apply the shared incremental set; the baseline is not replayed. |
| Clean earlier version from the same migration lineage | Review pending files and release compatibility, then apply later shipped up migrations. |
| Clean current embedded head from this migration lineage | No numbered migrations are replayed; beta metrics view provisioning still runs. |
| Dirty ledger | Up migration fails; investigate and resolve the failed operation before resuming. |
| Recorded version absent from this binary's set, including 23 | Migration fails with a missing-version error; do not invent or renumber files to make it continue. |
| Unknown or older consolidated history, even if its version number is familiar | Establish schema and history compatibility first; a matching integer alone is insufficient. |

The supported baseline-upgrade regression starts with the **actual current
`0001_init` SQL**, records clean version 1 through the migration library, and
then runs the shared incremental set. The fresh-install and baseline-upgrade
schema dumps must match in
`TestRun_FreshAndStamp1CohortsConvergeToIdenticalSchema`. This checks those two
specific paths, not arbitrary databases that have merely been assigned version
1. It also does not assert identical application data between installations.

## Dirty or incompatible migration state

Preserve the first error, release identity, ledger state and a database snapshot.
Inspect the failed migration and the actual tables, constraints, indexes and
relevant data on a restored copy. Determine whether the database contains the
state before the operation, after it, or a partial result. Do not assume all
prior changes were rolled back just because the command returned an error.

For `Dirty database version N`, repeated up attempts do not clear the flag.
For `no migration found for version N`, the binary cannot reconcile the recorded
version with its embedded source. Neither error is automatically repaired.

Do not blindly clear `dirty`, assign version 1, or stamp the current head.
Changing the ledger changes what the runner believes, not the schema or data.
Any metadata repair needs an explicit, reviewed recovery procedure backed by
schema/data inspection and a restorable backup. An older database that does not
match the current lineage may need its original migration history or a separate
upgrade procedure; this repository does not supply a universal conversion.

The failure-boundary tests deliberately corrupt bookkeeping on disposable,
known-good databases and then restore the known matching version. Those test
repairs are not production recovery instructions.

## Downgrades and recovery

Down migrations do not restore deleted data; they provide structural reversals only.

In particular, `0001_init.down.sql` drops the baseline objects. It is a full
schema reset, not a replay of older historical steps. Dropping a newer table can
also discard its contents. Running up again recreates structures and any seed
rows specified by the up scripts; it cannot reconstruct lost application data.

The shipped migration commands expose the up path. The Go `migrate.Down` helper
is used by migration audits; it is not a general rollback command for operators.
Do not feed arbitrary down files directly to `psql`, which bypasses the migration
ledger. Application rollback requires compatibility with the current schema;
restore-based recovery requires an explicit recovery point and a plan for writes
accepted since that point. See [production operations](../docs/runbooks/production.md).

The down-side checks are `TestDownMigrationsNeverRestoreData`,
`TestDownSideDetectorCatchesRestorationClasses`, and the database-backed
`TestRun_DownLeavesDeletedDataDeleted`. They verify that down migrations do not
claim to restore data. `TestRun_UpDownUpCycle` separately exercises the structural
cycle on a disposable database.

## Upgrade discipline after the baseline: expand-contract

- Every new up migration from **0016** starts with a phase marker:
  `-- expand-contract: expand — <what it adds>` or
  `-- expand-contract: contract — replaces expand NNNN_<stem>; <what it removes>`.
- An **expand** migration adds structures, constraints, policies, seed inserts
  or bounded idempotent backfills. It must not contain destructive statement
  classes: `DROP`, `TRUNCATE`, `DELETE FROM`, `ALTER COLUMN ... TYPE`, `RENAME`
  or `SET NOT NULL`.
- A **contract** migration names an earlier embedded expand migration that
  introduced the replacement. The version must be lower and the name must
  match the embedded predecessor. Ship the replacement alongside the old
  structure before removing the old structure in a later migration.
- The consolidated `0001` baseline is outside this incremental policy. The
  existing pre-policy exception is `0005`, which replaces `chk_provider` with
  a wider CHECK admitting `azure-openai` without changing existing rows. It is
  explicitly checked; it is not permission to add new undocumented exceptions.

`TestUpMigrationsExpandOnlyUnlessContract` checks the shipped up scripts and
`TestExpandContractREADMEStatesPolicy` checks this policy's version and marker
forms. `TestExpandContractDetectorCatchesViolationClasses` exercises forbidden
statement classes and invalid predecessor references;
`TestPrePolicyExemptionsStayLive` rejects obsolete exceptions. These are
structural guards, not a substitute for reviewing data compatibility or
rehearsing an upgrade on a representative restored database.

## Adding a migration

1. Allocate the next available version without reusing the reserved gap.
2. Add the matching up/down pair to both SQL directories with identical bytes.
   Keep released migrations immutable; introduce a new migration for a new
   schema change.
3. Apply the expand-contract rules and document destructive effects of the down
   side. Preserve the existing schema's tenant-isolation requirements.
4. Update this README's head, name, next available number and set size, together
   with any integration-test head constants affected by the new version.
5. Run the migration structural checks and database-backed fresh, upgrade,
   failure-boundary and up/down/up tests through the project's quality workflow.
   Retain source-matched evidence; a successful static check does not prove a
   database upgrade succeeded.
