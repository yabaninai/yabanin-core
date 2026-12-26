# Usage and impact accounting

Open **Budgets → Units & spend** to view one organization's recorded cost,
counterfactual cost, wallet credits, token usage and modeled CO₂e for a selected
time window. The cards summarize the same values as the detailed table; they
are not amounts to add together. The returned window and request count identify
the data being displayed. Changes to the time inputs take effect after **Apply
window**.

The underlying endpoint is `GET /api/units/spend?org_id=...`, with optional
RFC3339 `from` and `to` bounds. The endpoint rejects a window over 366 days
or ending in the future. Ordering and limits compare all fractional digits
before rounding to the storage grid.
Organization members need `analytics.read`;
root administrators can also view it. Viewing usage does not grant permission
to change budgets, credit balances or organization settings.

For this endpoint, raw request and credit transaction timestamps use `[from, to)`:
the start is included and the end is excluded. Adjacent windows therefore do
not count the same boundary event twice. Ledger and request timestamps can differ.
Both bounds are rounded up to PostgreSQL's microsecond grid, and the response
returns those effective bounds in UTC, retaining any fractional seconds.
The cost dashboard, service-key cost endpoint and monthly budget caps also
use half-open windows. The credits floor instead compares the current balance.

## What each quantity means

| Quantity | Source and interpretation |
| --- | --- |
| Recorded cost | Stored request-log cost scalars in USD (`internal:request_logs`). This provenance is independent of current pricing-catalog coverage. Unknown/unusable rows can make the amount unknown or leave an estimated subtotal; any legacy-cost row makes an otherwise-exact amount estimated. |
| What-if cost | Both USD lines carry `internal:request_logs`. For counterfactual USD, that label does not prove the amount came from a stored scalar: empty coverage yields exact zero by convention, and unknown coverage yields null, regardless of the stored subtotal. Under complete or partial coverage, a usable amount comes from stored scalars. The optional `pricing.pricing_catalog` citation describes the current catalog, not historical pricing. A historical zero may be a persisted default for an omitted what-if value and does not prove that a baseline was supplied. It is not an additional charge or a promise of invoice savings. |
| Credits spent | Usage settlements recorded in the wallet ledger during the window. One credit equals one USD cent. Ledger and request-log timing may differ. |
| Tokens used | Input plus output tokens from requests with recognized usage. Estimated usage is distinguished from provider-reported usage; rows with `usage_source: none` (or another unrecognized non-null value) are reported separately as unknown usage. A null `usage_source` is treated as provider-reported for this legacy-compatible read. |
| Estimated CO₂e | A model-factor calculation expressed in grams of CO₂ equivalent. It is not measured electricity use or a provider's verified emissions report. |

Monetary prices remain USD-based. Organization presentation settings do not
perform currency conversion. Credits, tokens and CO₂e are separate accounting
units, not exchangeable currencies or a universal resource meter.

## Recorded cost efficiency

The Units & spend view and its endpoint's `efficiency` object report recorded
USD per request-log row and per 1,000 input plus output tokens. These rates use
the same organization and effective window as the recorded USD and token
totals. A request row counts once, including failures and retries.
`failed_request_rows` counts rows with HTTP status 400 or higher or a non-null
stored error, such as a stream that failed after sending HTTP 200.
`retried_request_rows` counts rows with a positive recorded retry count. It is
a lower bound where retry attribution is missing, and can overlap with the
failure count. Retries do not add denominator rows or imply a separate charge;
the numerator is the stored actual-cost sum, not a reconstruction of upstream
attempt costs.

Each rate gives its denominator definition, unscaled count, scale and coverage
out of the report's non-shadow request rows. The formula is
`(sum of recorded USD / denominator count) × scale`, with scale 1 for request
rows and 1,000 for tokens. The API computes the rate in `float64` without
rounding to cents; the dashboard displays up to ten significant digits.

A rate is unknown when any actual cost is unusable or the denominator is
missing or zero. Token-rate coverage and fidelity reflect stored request-log
counts and provenance, not re-validation of the original provider payload.
Covered rows have non-negative input and output counts and `provider` or
`estimated` usage provenance; legacy null provenance is treated as `provider`.
A malformed provider-reported count stored as zero by a parser is
indistinguishable from a real zero. Provider-side validation is tracked
separately. Any uncovered row makes the token denominator null without
affecting the request denominator or the legacy totals. Legacy costs and
priced costs based on estimated usage carry estimated fidelity into both
rates. Estimated usage with independently
known cost (such as a cache hit) affects only the token rate. Successful tasks
are always unknown: Core request logs have task tags, not task outcomes.
These rates are not additive. Compare only like denominators, methods and
scope boundaries over comparable periods; never average rates across groups.

## Carbon calculation and coverage

For each non-shadow request with recorded token usage and a matching model
factor, the report calculates:

```text
estimated gCO2e = factor_g_per_million_tokens × (input_tokens + output_tokens) / 1,000,000
```

Factors come from the `carbon_factors` database table. No populated factor
catalog ships with the quickstart, and the dashboard does not currently provide
a factor editor. Operators must source and maintain suitable factors separately;
do not insert sample factors and present the resulting values as real emissions.

The calculation matches factors by model name. If several factors match, it
prefers one marked verified, then uses provider order as a deterministic tie
break. Request logs do not identify the physical provider for this calculation,
so that selection cannot establish which provider or data center performed
inference. The `verified` flag is factor metadata, not independent verification
of emissions: provider, hardware, regional power mix and measurement uncertainty
are not established by this report.

Coverage and fidelity affect both the amount and its quality label:

- An empty window reports a known zero. In a nonempty window, requests whose
  `usage_source` is neither `provider` nor `estimated` lack reportable token
  usage; if all requests lack recorded usage, the amount is unknown, not zero.
  Missing-usage rows are counted in the coverage note and excluded from the sum.
- Rows with usage but no matching factor are excluded, not treated as zero.
  If no row can be modeled, the amount is unknown; with some modeled rows, the
  report retains their subtotal, labels it estimated and notes the excluded
  rows. A numerical subtotal, including zero, is not proof of complete coverage.
- Estimated token usage and factors not marked verified contribute to the
  modeled amount but make its fidelity estimated. A fully covered amount can
  therefore be estimated; the API's `exact` label applies only when its included
  usage and selected factors meet the exact accounting criteria. Neither label
  establishes physical measurement. The dashboard calls this **Estimated CO₂e**.

The read-only cap-status view compares the amount with
`YABANIN_CARBON_BUDGET_GRAMS` only when the setting resolves to a configured
limit and coverage is complete. The setting accepts only a positive finite
gram limit; zero, unset, or malformed values resolve to no limit (`null`), not
to a zero-gram limit. Without a configured limit comparison status is unknown,
even when usage is a known zero (as in an empty window). Missing usage or a
missing factor also makes comparison status unknown, even when the amount
retains a known partial subtotal; estimated usage or an unverified factor alone
does not prevent comparison when coverage is complete. An unknown amount
(`null`) is distinct from a known zero, and an unconfigured limit (`null`) is
distinct from a configured limit. A known amount may still be shown when status
is unknown. An endpoint unavailable on a deployment is a separate availability
condition, not a zero amount or an unknown measurement. This view does not
enforce a gateway emissions quota. Water consumption and electricity in kWh are
not tracked by this report.

## Prices and data quality

The detailed view retains each amount's unit, data-quality label, source and
available notes. Null amounts remain unknown; tiny nonzero amounts must not
appear as zero merely because of display rounding. Recorded and what-if USD
rows remain separate even when both are zero or unknown.

The pricing metadata includes a pricing timestamp and, when available, a
reference-catalog version and digest. The citation is optional and separate
from coverage. For this report, current-price coverage means that a
`models_pricing` database row exists with `effective_to IS NULL` for the model:
either the `openai-compat` default-provider row or a provider/model match via
`models_registry`. It does not run the serving pricer's full alias or canonical
provider resolution, cache, or fallback behavior, and the file-backed pricer
does not determine this coverage. A catalog citation therefore does not prove
that a model is covered or identify the source used for historical spend.
Root administrators can inspect the reference catalog, preview a pricing-pack
diff and promote an accepted pack through the Rates interface. Neither that
catalog nor current coverage establishes the provenance of each historical
request-log cost or guarantees a match with a provider's final invoice.

The bundled reference prices cover a limited set of models and may be outdated.
Configure current database prices before relying on current-price coverage
information. The API's `pricing.unpriced_models` field may identify unpriced
models, but the Units & spend view does not render that list. Its coverage
notices identify unknown usage, missing model factors and legacy cost rows; a
successful API response alone does not mean the data is complete.

### USD line fidelity and independent reads

The recorded USD line uses the cost values already stored on non-shadow request
logs and reports `internal:request_logs` provenance. It does not derive its
amount or provenance from the current pricing catalog. Rows marked
`unknown_price` or `no_usage`, rows with a null cost, and non-finite costs are
excluded from its sum. If every request row has an unusable cost, the amount is
unknown (`null`), not zero. If only some rows are unusable, the known subtotal is
retained with estimated fidelity and an exclusion note. Any legacy-cost row
makes an otherwise-exact subtotal estimated. A usable zero scalar is retained
as a known zero.

Both USD lines carry `internal:request_logs`. For counterfactual USD, that
label does not prove the amount came from a stored scalar. The optional
`pricing.pricing_catalog` citation describes the current catalog, not historical
pricing. The counterfactual amount follows the separately read pricing coverage
state:

- `empty` coverage returns exact zero for counterfactual USD by convention,
  independent of the request-log aggregate's population or stored subtotal.
  This reports an empty pricing population only; it does not prove that the
  independent pricing report's request population agrees with the separate
  actual/what-if/token aggregate, carbon aggregate, or credit-ledger read. A
  nonempty independent aggregate can coexist with empty pricing coverage.
- `unknown` coverage returns an unknown counterfactual amount (`null`),
  independent of any stored request-log subtotal. It is not a simulated zero.
- `complete` or `partial` coverage can return the recorded counterfactual scalar
  subtotal with simulated fidelity, but the amount is still `null` if no usable
  counterfactual scalar remains. A zero scalar is excluded when it is
  ambiguous because the row has `unknown_price`/`no_usage` cost status or
  `usage_source: none`; it is not accepted as a known-zero baseline. If every
  counterfactual row is unavailable or excluded, the result is `null`. If known
  values remain, their subtotal is returned with an exclusion note only when at
  least one counterfactual row was actually excluded; otherwise, no exclusion
  note is added.

Actual USD, counterfactual USD, tokens, requests, `unknown_usage_rows`, and
`legacy_cost_rows` come from the same single request-log aggregate read.
If the combined token total cannot fit in a signed 64-bit integer, the token
line and token rate are both unknown; the other quantities are unaffected.
`unmodeled_carbon_rows` comes from the separate carbon aggregate. Pricing metadata
uses an independent request count, and credits come from the wallet
ledger. They use the same effective time bounds but are not a shared database
snapshot, so concurrent changes can make their populations differ. Pricing
coverage governs the what-if line, not recorded actual cost or tokens; empty
coverage does not imply zero actual cost or usage. The scalar fields are reported
as stored: the endpoint does not reconstruct per-request prices from the current
catalog, reprice old rows, or backfill historical values. A historical
counterfactual producer may have omitted the what-if value and persisted its
default zero; the stored value alone cannot distinguish that from an explicit or
rounded zero and does not prove that a baseline was supplied.

For local workload scenarios without a running gateway, use the
[offline spend audit](audit.md). Its routing and cache projections remain
simulations, separate from recorded usage and invoice charges.

## Multidimensional cost components (persistence + replay lineage)

In **Cost → Dimensional observations**, enter both a meter and a unit to read
one exact stored meter/unit pair, or leave both blank to read all pairs. The
admin session API, `GET /api/admin/dimensions/components?org_id=…&meter=usage.cost&unit=USD`,
applies the same case-sensitive pair to the page and its count. It echoes the
pair even when no observations match. Each value must be 1–128 bytes of valid
UTF-8 without ASCII control bytes. Lookup preserves whitespace, even at the
edges, so it can select values already stored by direct component writers.
An unknown quantity stays in the result without a value. No conversion,
summation or correction reconciliation occurs in this read; rows with the same
pair can still differ by method, factor version, or measurement boundary.

The API also accepts a request ID and a half-open event-time window `[from,to)`;
the dashboard's observation filter can be combined with its request ID input.
Model and provider are not bound to dimensional observations by this read. The
cost dashboard's provider and days filters do not apply to these observations.
Advanced company analytics are outside this read: organization, team, project,
cost center, user, agent, task, session, request, provider, model, version,
region, environment, tool, time, policy and scoped custom dimensions as governed
company-level joins. That boundary does not restrict Core's basic slices.

Preview3 adds storage for per-request dimensional cost components (USD
fees, internal credits, energy, emissions or other configured units)
alongside the monetary request log. The `dimensional_components` table
persists every validated field of the component contract with exact decimal
text: a quantity never passes through a float, a missing quantity stays
unknown instead of reading as zero, and an explicit zero is stored as a
real zero. Provenance (method, source, factor version), measurement
boundary, precision, optional bounds, lifecycle and correction references
are stored per component, keyed by organization, tenant, event and
component identity. Reads are organization-scoped and return only the
requested tenant's rows.

Replay semantics (CM-00-03): the delivery identity is the
`(org, tenant, event, component)` key itself. An exact replay — every
immutable field equal in its canonical stored form — deduplicates: success,
no second row, no doubled quantity. A replayed identity whose payload
differs in any field is a typed conflict that names the first differing
field and never stores as an update; stored rows are immutable, and the
`INSERT ... ON CONFLICT ... DO NOTHING` arbiter keeps concurrent duplicate
deliveries at exactly one row. A fresh corrected component must reference a
predecessor that resolves to exactly one stored row in its own tenant that
also matches the value-binding pair contract (its event id differs; meter
and unit agree): missing, ambiguous, cross-tenant and pair-incompatible
references are typed rejections that persist nothing, so correction chains
stay explicit and append-only. On acceptance the store binds the resolved
predecessor's event id on the stored row (`corrects_event_id`, shipped in the
`0001_init` baseline): lineage is decided once at admission, a replay's dedup verdict rides
that stored binding — later predecessors with the same component id cannot
orphan or re-point an accepted correction, and a replay never re-resolves —
while a row whose reference could not be resolved (ambiguous legacy data)
refuses its exact replay fail-closed instead of guessing lineage.

### Saved observation report

On **Cost**, save or reopen one private report per administrator and organization.
The version-1 definition pins a request ID and a half-open event-time window
`[from, to)` of at most 31 days in the default tenant, whose ID is the canonical
organization UUID. It stores
the definition, not a snapshot of the observations. Reopening reads current
records and keeps their meter, unit, precision, method and factor version; it
does not compute totals, convert units or export CSV. The `total` field
counts matching observation rows across pages; it does not sum quantities.

Machine clients use the same admin session API: `PUT
/api/admin/dimensions/report-presets?org_id=<uuid>` with CSRF and a JSON body containing
`request_id`, `from`, and `to` (RFC3339 with at most nine fractional digits), then
`GET /api/admin/dimensions/report-presets?org_id=<uuid>&page=1`. Both operations
require an active administrator who is currently platform root or has
`analytics.read` in the addressed organization. Neither accesses another
administrator's slot. The GET authorization, definition and observations all
use one database snapshot. A revocation committed before that snapshot denies
the read; a revocation committed after it does not recall the in-flight snapshot.
Missing and unauthorized reports both return `404`. The optional
page number does not change the saved filters; attempts to override filters
are rejected. Gateway and agent keys are not admin sessions.

The report definition table ships in the `0001_init` baseline. There is no
backfill and older services can ignore the table.
SQL checks the timestamp text lengths, not timestamp or window validity. The
service validates on save and again on read. An invalid stored definition returns
`409` without querying observations; save a valid replacement to recover.
Stop report readers and writers before downgrading and back up definitions if
needed: rollback drops saved reports, not observations.

### Calculation methods (versioned data)

A calculation method is stored as data, not code: a strict JSON document
admitted once per organization under `(method_id, version)` and stored
verbatim with the SHA-256 of its exact bytes (`0001_init` baseline). Registering the
same bytes again returns the same identity; different bytes for a stored
version are refused, so a result that carries a version's digest can always
be recomputed from that version.

A document names its `unit` and its `inputs` — each a name with the meter and
unit its observations must carry — and runs ordered `steps`. A step is one of
three forms and nothing else:

- `add` sums two or more earlier values that share one unit;
- `multiply` scales one earlier value by an exact decimal constant;
- `divide` divides one earlier value by a positive exact decimal constant.

A multiply or divide step declares the unit of its result, which is how a
price or a tariff converts a measured quantity; the last step must produce
the method's unit. A step reads only inputs and earlier steps, so there are
no loops, and every input and every step but the last must be read by a later
step. Unknown members are refused, so a method cannot name a model. Admission
also refuses a zero divisor, a unit mismatch, and constants beyond the
decimal limits (38 significant, 18 fractional digits).

```json
{"method_id":"energy.cost","version":1,"unit":"USD",
 "inputs":[{"name":"compute","meter":"energy.grid","unit":"Wh"}],
 "steps":[{"id":"kwh","op":"divide","of":["compute"],"by":"1000","unit":"kWh"},
          {"id":"cost","op":"multiply","of":["kwh"],"by":"0.15","unit":"USD"}],
 "rounding":"exact","scale":18}
```

Evaluation is exact: no intermediate value passes through a float. Every step
lands at the method's `scale` (0 to 18 fractional digits): `half_up` rounds a
surplus away from zero, and `exact` refuses a result the scale cannot hold. A
result beyond 38 significant digits is refused, never rounded to fit.

Applying a method to stored observations appends one new component in one
transaction. The identity of a result is the method digest plus the ordered
observation set, so applying the same method to the same observations again
returns the stored result instead of a second row. A reported result is never
rewritten; a correction is a new component that names its predecessor. The
identity covers only the method version and the observation set, so a
correction binds another observation set or another method version: the same
version over observations it already priced is the stored row, and asking for
it as a correction is a replay conflict. The result row carries the method id
as its meter, the digest in `formula`, the version in `factor_version`, and
the observation set in `method_inputs`. A method reads only directly
delivered observations, never another method's result, and the observations
of one application must share a tenant, request and task. One observation
feeds at most one input, so it is never counted twice, and the whole binding
is checked before the transaction opens.

Only applying a method writes a method result. A JSON or CSV delivery that
claims the `dimensional_method` source kind or a `calc:` identity is refused
as a contract violation before anything is stored: a result is recomputable
from its registered document and its bound observation set, and a delivered
row would be neither.

A result meter is not registered in the meter registry and does not pass the
registry's unit gate, which applies to delivered observations. The method
document is the result meter's registry: it is immutable and declares the
unit. Input meters are checked at application instead — every bound
observation must carry exactly the input's meter and unit.

Limits: a document is at most 8192 bytes with at most 16 inputs and 32 steps,
and one application binds at most 64 observations in total. This revision
provides the store operations only; no API route or dashboard registers or
applies a method yet.

### Emission-factor packs (data with explicit uncertainty)

An emission-factor pack is a strict JSON document
(`schema_version` `emission.factors.v1`), not code: grams of CO₂e per
declared unit. Each factor carries a `factor_id` and `version`, a `region`,
a `provider` label (the provider or model family), calendar dates
`valid_from`/`valid_to`, its `value` as a quoted exact decimal, the `unit`
the value is per, and an explicit uncertainty `class`:

- `measured` or `modeled`: a positive `value`, with optional `lower`/`upper`
  bounds that must be complete, ordered and contain the value;
- `unknown`: the factor is declared without a value and without bounds.

```json
{"factor_id":"grid.eu","version":1,"region":"EU","provider":"grid",
 "valid_from":"2025-01-01","valid_to":"2025-12-31","value":"0.276","unit":"kWh",
 "uncertainty":{"class":"modeled","lower":"0.2","upper":"0.4"}}
```

Evaluation is pure and exact: a quantity times a factor never passes through
a float, and a stated range is scaled by the same quantity. The result
carries the factor id, version, uncertainty class and bounds. **Unknown is
never zero:** when no factor covers the requested region, provider, unit and
date — missing, expired or not yet valid — or when the pack declares the
factor as `unknown`, the result has class `unknown` and no numeric total. A
zero is reported only for an explicit zero quantity under a present factor.
A product beyond 38 significant digits, or one needing more than 18
fractional digits, is refused rather than rounded. Admission refuses unknown
members, a factor id and version declared twice, two factors covering one
region/provider/unit on the same day, non-positive values, one-sided or
inverted bounds, a value outside its own bounds, and malformed dates.

Core ships one synthetic pack, staged with the vertical and residency assets:

| Pack ID | File in `packs/emissions` | SHA-256 of the shipped bytes |
| --- | --- | --- |
| `emission_factors_synthetic` | `emission_factors_synthetic.json` | `098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99` |

Both gateway images stage the file under `packs/emissions` beside the
executable after checking it against the pin; `make release-artifacts` and
`make audit-dist` stage it the same way and list it in `SHA256SUMS`. The
release gate, `release_evidence.py` and the air-gap verifier check it against
the pin above. It is not part of the residency archive.
`LoadShippedEmissionPack("", "")` reads it from `packs/emissions`
beside the executable, or from the absolute directory in
`YABANIN_EMISSION_ASSETS` (the shipped pin still applies). **Its factors are
synthetic placeholders for tests and demos, not real emission factors**, and
they do not feed the Estimated CO₂e line above. An operator may substitute a
replacement by supplying a directory and its SHA-256 together; the
replacement must declare the shipped pack id, so one pack cannot answer for
another, and unpinned bytes are never read.

Limitation: this revision provides the evaluator and the loader only. No
store operation, API route, dashboard or startup step applies or loads a
factor yet, and the synthetic pack is not a verified emissions inventory.

### Internal eco units and carbon-credit evidence (separate ledgers)

Preview3 adds two organization-scoped ledgers that share nothing with each
other or with any accounting table (shipped in the `0001_init` baseline). Neither is a balance
in the sense of the Units & spend cards above, and neither feeds them.

**Internal eco units.** A unit version is data: a `unit` name, a `version`,
the declared CO2e unit (`gCO2e`), an exact decimal ratio — a `co2e_quantity`
of CO2e per `per` units — and the emission-factor version it cites. The
store admits a version against an admitted emission-factor pack (the
shipped synthetic pack or an operator's pinned replacement), and the unit
inherits that factor version's uncertainty class, `measured` or `modeled`.
A factor the pack does not declare, or declares without a value, lends no
class, and the version is refused. A stored version is never updated:
registering the same definition again returns it, another definition under
the same unit and version is refused, and a changed ratio lands as the next
version.

A unit **balance** is not stored. It is derived by one read over the
recorded emission results of one organization and one tenant: every exact
result in grams CO2e is summed once and converted once
(`sum × per ÷ co2e_quantity`), and the conversion is exact or refused — a
result beyond 38 significant digits is an overflow, and a ratio with no
exact decimal form at 18 fractional digits is an inexact error; nothing is
rounded. Money and every other unit never match the read, so a balance never
derives from spend, credits or prices. An estimated or unknown result carries
no exact quantity: it is counted in the balance's `excluded` count and never
summed, so a balance with `excluded > 0` is not the organization's whole
emission record. A result that a stored correction supersedes is left out
and its successor counts. No results at all is the known zero. The balance
carries the unit version, the inherited uncertainty class and the factor
reference.

**Carbon-credit evidence.** A certificate record states what the
organization holds: registry id, serial, vintage, an exact quantity, the
registry's issued instant and a status. Its lifecycle is its own:
`recorded` → `retired` → `expired` or `revoked`. Recording stores the record
once. Recording it again is a replay that answers with the stored record and
its current status, while the same registry and serial with another vintage,
quantity or issued instant is a conflict and never an update. Retiring
stores the SHA-256 of the retirement evidence and the retirement instant;
retiring again with the same evidence is a replay, and other evidence is a
conflict. A retired certificate then expires or is revoked with its
retirement facts as recorded; a certificate that was never retired never
leaves `recorded`. Every write is one transaction, and every lifecycle write
is guarded by the status the record was read in, so a repeated or concurrent
step cannot move a certificate twice.

Recording a certificate verifies nothing. The status `recorded` means only
that the organization wrote the record: no registry is consulted, the
evidence digest is not checked against any document by this release, and
recording or retiring a certificate changes no recorded emission result and
no unit balance. The certificate table has no foreign key into any
accounting table on purpose. These records are evidence an organization
keeps. They are not a verified offset, a net-emissions figure or a
compliance claim.

Limits: this revision provides storage and store operations only. No API
route, dashboard or startup step registers a unit, derives a balance,
records a certificate or moves its lifecycle yet. Certificate instants must
be microsecond-aligned; the store refuses a finer instant rather than let
the storage carrier truncate it. A schema reset through the baseline down
migration drops both ledgers
with their rows.

Only the admin API's observation ingest and the store operations write these
components; there is no gateway ingestion or dimensional budget enforcement
here. The **Units & spend** cards do not include these components and monetary
request-log reads and writes are unchanged.

## Dimensional totals and allocation

Open **Budgets → Dimensional report**, or call the same read with an admin
session: `GET /api/admin/dimensions/report`. The caller must be root or have
`analytics.read` in `org_id`; unauthorized organizations return 404. Select
one tenant (defaults to the organization UUID), one `meter`, one `unit`,
`from` and `to` (RFC3339, at most 31 days), and a `slice`. Bounds are compared
on event time at nanosecond precision as `[from, to)` and echoed in UTC.
Query parameters are single-valued; a repeated or comma-separated unit is
refused. Other units of a historical meter are not converted or summed.
An authorized organization reader can name any tenant label within that
organization. These labels are logical subnamespaces, not permission boundaries.

| Slice | Cell key |
| --- | --- |
| `request` | Stored request ID. |
| `model` | Recorded model used on one unambiguous non-shadow request log in the same organization. |
| `provider` | Recorded provider when the request has complete sealed attempt evidence, at least one executed attempt, and all possibly executed attempts are known to have executed at the same provider. |
| `day` | UTC calendar day (`YYYY-MM-DD`), including empty days and partial days at either edge. |
| `meter` | The selected meter, including when empty. |

Model and provider slices return `attribution_basis: visible_history_correlation`,
not an invocation binding: observations have no invocation ID. The join is
available only for the default tenant because request history has no tenant
label. A unique match on client-supplied `X-Request-ID` can be wrong when the ID
was reused, especially if another row is outside the service region and hidden
by `request_logs` row-level security. Missing or ambiguous visible attribution
uses a null key; it does not change the coverage of a known quantity. For
provider attribution, `executed` means the provider answered, not that the
attempt succeeded, and does not prove the attempt consumed the measured quantity.
No provider is inferred from a URL or the current registry. `group_key` optionally selects a single request,
model or provider cell, even when no row matches. With no key or data, these
slices return one unknown cell with a null key; they do not invent a population
of missing requests. Keys sort ascending (null first). `page` and `page_size`
default to 1 and 50 (maxima 1,000,000 and 100); `total_groups` is independent
of the page. Separate page requests may see newly recorded data.

Each cell returns `key`, `unit`, `quantity` (canonical decimal string or
null), and `coverage`:

- `exact`: at least one scalar and every selected observation has an exact
  scalar. Exact concerns the recorded quantities, not physical verification.
- `estimated`: at least one scalar and at least one estimate or missing
  scalar. The amount is the known subtotal, not a complete measurement.
- `unknown`: no scalar (including no rows or bounds-only evidence). The
  quantity is null; only a recorded scalar can yield a known zero.

Totals sum only rows with `boundary: measurement`. A bound correction
replaces its predecessor across all windows; unresolved or competing
corrections, or a lineage deeper than 64 corrections, cause a refusal for
selected rows. This is a current corrected
read, not a published snapshot or a historical restatement API. At most
10,000 raw observations may match the organization, tenant, meter and time
window, before filtering units or applying corrections; narrow the window if
it exceeds that bound. The report does not infer missing observations,
produce physical confidence intervals, or net across meters.

Optionally set `pool` to one shared-resource `source_ref` declared consistently
on the pool measurement and its allocation rows in the same tenant, meter,
unit and window. The stored `allocation` boundary identifies shares; the
report does not compute weights or assign new shares. A pool admits one
measurement and at most 100 request share groups; duplicate measurements,
mixed units, arithmetic overflow or known shares over the pool total are
refused with 422. A pool missing its measurement or any share scalar has
unknown `unallocated`. Otherwise `allocation.total` equals the sum of
`allocation.shares` plus `allocation.unallocated` exactly, with no rounding.
For example, 10.25 Wh with shares of 3.10 Wh and 4.15 Wh leaves 3.00 Wh
(canonical wire quantities `"10.25"`, `"3.1"`, `"4.15"`, `"3"`). Shares
and remainder are separate from measured totals, not additional energy.
Allocation covers the whole requested window regardless of group key or
page. An absent pool returns unknown total and remainder with no shares;
other organizations' observations are never consulted for the result.
