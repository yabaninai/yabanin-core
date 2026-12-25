# PostgreSQL migrations

Yabanin uses `golang-migrate` and embeds its SQL migrations in the application.
The unified `yabanin migrate` command and the standalone `yabanin-migrate`
executable call the same [migration runner](../pkg/migrate/migrate.go).
Run the binary built from the release you intend to deploy: changing SQL files
beside an existing binary does not change its embedded migration set.

## Current schema and numbering

- Current embedded head: **0001** (`init`). A successful migration to this
  head records `version = 1` and `dirty = false`.
- Next available migration number: **0002**.
- The shipped set contains exactly **one up/down pair**: `0001_init`. There is
  no reserved gap and no other shipped version; a fresh install applies the
  whole schema and seed set in that single migration.
- Files use the format `NNNN_name.up.sql` and `NNNN_name.down.sql`, with a
  four-digit version and a lowercase descriptive name. Each version has exactly
  one matching pair.
- [This directory](.) is the readable source copy. The same SQL files must be
  byte-identical in [the embedded directory](../pkg/migrate/migrations).
  `TestEmbeddedMigrationsInSyncWithRoot` checks both file membership and bytes;
  the numbering tests check pairs, uniqueness, contiguity and this README.

**Single-pair set.** The shipped set is exactly the `0001_init` pair carrying
the final clean schema and seed set. No upgrade path from any earlier
migration numbering is shipped or supported — there are no existing
installations to migrate. Numbering restarts here: the first future schema
change takes `0002`.

`0001_init` is the consolidated schema and seed-data baseline, written as
direct `CREATE`/`INSERT` statements in dependency order. It is the final shape
of the schema, not a replay of historical steps: it contains no column
evolution, no backfill updates and no expand/contract staging. Its seed data
carries no `models_registry` rows: a fresh install lists only the models an
operator configures. The seeded rows are the operational reference data the
schema itself expects (`models_pricing`, `provider_jurisdictions`,
`reseller_pricing`, `log_export_watermark`, `telemetry_consent`).

Under the shipped runner the baseline applies as one transaction: the
migration file reaches the server as a single statement batch, so a failed
first apply leaves no partial structure behind (only the dirty ledger row).

The baseline structure includes, among the rest of the schema: encrypted MCP
credential storage, durable approval-operation state, the active rates
catalog, allowed MCP grant actions, durable security-event documents with
row-level security, inventory assets, the fleet installation registry,
per-invocation accounting identity (request admissions, terminal facts,
invocation-keyed settlement and credit dedupe), retained tool facts and
request-payload grants bound to their request rows, tenant-safe session
attribution, durable policy-decision identity, per-request dimensional
cost-component storage with its meter/source registry, CSV observation
identity, lineage binding, verified chat routes with proof invalidation, the
guard pack revision pin, sealed per-invocation attempt sets, calculation
methods as data, internal eco units and carbon-credit evidence, private saved
dimensional report definitions, and the stored `event_time_unix_i` image with
its read indexes. The DDL also carries identity columns,
`ALTER SEQUENCE … OWNED BY` sequence ownership, and `ENABLE`/`FORCE`
row-level security. A schema object's presence does not by itself establish that
a feature is configured, enabled or exposed by a particular deployment.
Consult the SQL files for exact columns, constraints and policies.

Some baseline structures are storage surfaces only, and their admission rules
live outside SQL:

- The dimensional meter/source registry (`dimensional_meters`) is a schema
  prerequisite only: it does not expose registry API or store operations. Its
  intended version-per-definition convention is not enforced as append-only by
  SQL; authorized writers must enforce it. The checks constrain version and
  boundary, not empty text, source validity, or unit semantics. Row-level
  security depends on `app.current_org` and does not constrain PostgreSQL
  superusers or roles with BYPASSRLS. Use a restricted role and explicit
  organization predicates.
- Calculation methods (`dimensional_methods`) expose no registration or
  application route. The document grammar and its admission rules live in
  `pkg/dimensions`; SQL constrains the version and the document size, nothing
  else, so writers must admit a document through `ParseMethod` before storing
  it. A result's `method_inputs` is written once, in the transaction that
  stores the result. Only applying a method writes a row with the
  `dimensional_method` source kind or a `calc:` identity, and the store refuses
  a delivery that claims either. The immutability trigger covers ordinary
  writers' `UPDATE` and `DELETE` only: `TRUNCATE`, and a role that can alter
  triggers, are not constrained by it.
- Internal eco units and carbon-credit evidence (`eco_units`,
  `carbon_credit_certificates`) expose no registration, balance, recording or
  lifecycle route. SQL constrains the unit, the status, the digest shape and
  the pairing of the retirement facts with the status; the decimal texts, the
  vintage, the instants and the uncertainty class are admitted by the store
  through `pkg/dimensions` before any statement runs. A unit balance is
  derived by a read and is never stored. Recording a certificate verifies
  nothing: the status `recorded` means only that the organization wrote the
  record. The immutability and no-delete triggers cover ordinary writers'
  `UPDATE` and `DELETE` only.

## Before applying migrations

1. Identify the database, application release and existing migration history.
   Use the same PostgreSQL target and region configuration as the intended
   deployment. Do not point a rehearsal at a production database.
2. Take a verified backup, retain the encryption keys needed to read its data,
   and rehearse restoration into a separate database. See the
   [backup and restore rehearsal](../docs/runbooks/backup-restore-rehearsal.md).
3. Review the baseline and application compatibility. Coordinate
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
| Empty database, no migration ledger | Apply the `0001_init` baseline; finish at the current embedded head with a clean ledger. |
| Clean current embedded head from this migration lineage | No numbered migrations are replayed; beta metrics view provisioning still runs. |
| Dirty ledger | Up migration fails; investigate and resolve the failed operation before resuming. |
| Recorded version absent from this binary's set | Migration fails with a missing-version error; do not invent or renumber files to make it continue. |
| Unknown or older history, even if its version number is familiar (for example a stand recorded by the pre-collapse chain) | Establish schema and history compatibility first; a matching integer alone is insufficient. |

A fresh install and the documented down-to-zero reset followed by a fresh
re-install converge to one and the same schema:
`TestRun_FreshAndDownUpRoundTripConvergeToIdenticalSchema` compares schema-only
dumps of both stands byte-for-byte. This checks those two specific paths, not
arbitrary databases that have merely been assigned version 1. It also does not
assert identical application data between installations.

## Dirty or incompatible migration state

Preserve the first error, release identity, ledger state and a database snapshot.
Inspect the failed migration and the actual tables, constraints, indexes and
relevant data on a restored copy. Determine whether the database contains the
state before the operation, after it, or a partial result. Do not assume all
prior changes were rolled back just because the command returned an error.

For `Dirty database version N`, repeated up attempts do not clear the flag.
For `no migration found for version N`, the binary cannot reconcile the recorded
version with its embedded source. Neither error is automatically repaired.

Version 0 is not a valid ledger position in the single-pair set: the source
defines no migration at version 0, so a ledger row forced there is refused
with `no migration found for version 0`. The nothing-applied position is the
empty ledger (written by `migrate force -1` in the Go helper's terms), not a
version 0 row.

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
schema reset, not a replay of older historical steps. Dropping a table can
also discard its contents. Running up again recreates structures and any seed
rows specified by the up script; it cannot reconstruct lost application data.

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

## Baseline discipline: final shape

The single shipped up migration IS the baseline itself, so it must carry the
final shape only — direct `CREATE`/`INSERT` in dependency order, with the
final column set, constraints, policies, grants and triggers. It must not
contain destructive or evolution statement classes: `DROP`, `TRUNCATE`,
`DELETE FROM`, `ALTER COLUMN ... TYPE`, `RENAME`, `SET NOT NULL`,
`ADD COLUMN` or column evolution steps that would mean the baseline carries
history instead of the final shape. Out-of-line
`ALTER TABLE ONLY ... ADD CONSTRAINT` (pg_dump style) and
`ALTER COLUMN ... SET DEFAULT` (final defaults) are final-shape statements.

The shipped set has no upgrade steps, so no expand-contract discipline
(phase markers, contract citations, pre-policy exemptions) and no marker
convention are shipped. `TestBaselineUpIsFinalShape` checks the shipped up
script against
these statement classes and
`TestBaselineFinalShapeDetectorCatchesViolationClasses` exercises every
forbidden class so the check cannot pass vacuously. These are structural
guards, not a substitute for reviewing data compatibility or rehearsing an
install on a representative database.

## Adding a migration

1. Allocate the next available version (`0002` for the first future change)
   without reusing a shipped number.
2. Add the matching up/down pair to both SQL directories with identical bytes.
   Keep released migrations immutable; introduce a new migration for a new
   schema change.
3. Document destructive effects of the down side. Preserve the existing
   schema's tenant-isolation requirements.
4. Update this README's head, name and next available number, together with
   any integration-test head constants affected by the new version. The
   final-shape guard pins the single-baseline invariant
   (`TestBaselineUpIsFinalShape` requires exactly one shipped pair); when the
   second migration ships, re-anchor that guard to the new set in the same
   change, the same way the head pin is re-anchored.
5. Run the migration structural checks and database-backed fresh,
   failure-boundary and up/down/up tests through the project's quality
   workflow. Retain source-matched evidence; a successful static check does
   not prove a database upgrade succeeded.
