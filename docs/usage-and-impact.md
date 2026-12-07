# Usage and impact accounting

Open **Budgets → Units & spend** to view one organization's recorded cost,
counterfactual cost, wallet credits, token usage and modeled CO₂e for a selected
time window. The cards summarize the same values as the detailed table; they
are not amounts to add together. The returned window and request count identify
the data being displayed. Changes to the time inputs take effect after **Apply
window**.

The underlying endpoint is `GET /api/units/spend?org_id=...`, with optional
RFC3339 `from` and `to` bounds. Organization members need `analytics.read`;
root administrators can also view it. Viewing usage does not grant permission
to change budgets, credit balances or organization settings.

The window is half-open, `[from, to)`: a request or ledger settlement counts
when its timestamp is at or after `from` and strictly before `to`. A row
landing exactly on `to` belongs to the next window, never to both, so two
adjacent windows sum to the unsplit result for each additive quantity that is
a number in both windows: the request count, tokens, credits spent, recorded
cost, what-if cost and estimated CO₂e grams (the last only while both reads
see the same factors). The request count is always a number. An amount can
be unknown in one window — CO₂e without a factor, cost without pricing
coverage, tokens without recorded usage — and an unknown amount is never a
number to add; each window carries its own coverage notices.

The same convention applies to the cost report behind the dashboard
(`GET /api/analytics/{org_id}/cost`, which takes `days`, up to 366, instead
of explicit bounds), to its service-key mirror `GET /internal/analytics/cost`
with the same limit, and to the calendar-month budget view. There the USD and
CO₂e caps measure the single month the response advertises, while the credits
floor is a current-balance comparison: the wallet balance carries no date, so
a top-up or settlement from an earlier month still moves it. Only
`GET /api/units/spend` rejects a window longer than 366 days or ending in
the future with 400; other read endpoints that accept `from` and `to` keep
their own validation.

Timestamps are stored to the microsecond. A bound with finer precision is
rounded up to the next microsecond before the comparison, so it never drops
rows that lie strictly before it. RFC3339 allows more than nine fractional
digits; such a bound is valid, its digits count for the 366-day and future
checks, and the response's `window` shows it rounded up to the next
nanosecond, the first instant a timestamp can hold at or above it, which
selects the same rows. Replaying the echoed `window` therefore reads the same
rows, except for a request whose UTC year falls outside 0000–9999: it is
echoed in a form the endpoint does not accept back.

## What each quantity means

| Quantity | Source and interpretation |
| --- | --- |
| Recorded cost | Request-log cost in USD, using the configured pricing data. Coverage and legacy cost rows affect its quality label. |
| What-if cost | A counterfactual cost projection for the window. It is not an additional charge or a promise of invoice savings. |
| Credits spent | Usage settlements recorded in the wallet ledger during the window. One credit equals one USD cent. Ledger and request-log timing may differ. |
| Tokens used | Input plus output tokens from requests with recorded usage. Estimated usage is distinguished from provider-reported usage; missing usage is reported separately. |
| Estimated CO₂e | A model-factor calculation expressed in grams of CO₂ equivalent. It is not measured electricity use or a provider's verified emissions report. |

Monetary prices remain USD-based. Organization presentation settings do not
perform currency conversion. Credits, tokens and CO₂e are separate accounting
units, not exchangeable currencies or a universal resource meter.

## Carbon calculation and coverage

For a request with token usage and a matching configured model factor:

```text
estimated gCO2e = factor_g_per_million_tokens × (input_tokens + output_tokens) / 1,000,000
```

Factors come from the `carbon_factors` database table. No populated factor
catalog ships with the quickstart, and the dashboard does not currently provide
a factor editor. Operators must source and maintain suitable factors separately;
do not insert sample factors and present the resulting values as real emissions.

The current calculation matches factors by model name, preferring a verified
factor when several exist. It does not establish which physical provider or
data center performed inference. Provider, hardware, regional power mix and
measurement uncertainty are not independently verified by this report.

Missing factors are not treated as evidence of zero emissions. If all requests
with usable token counts lack factors, the carbon amount is unknown. With partial
factor coverage, the view reports a subtotal and missing-factor notices. Missing
token usage is reported separately: a window with no usable token rows can have
a zero carbon total even when requests exist. Always read the coverage notices
and request count before interpreting a value, including zero.

The API's `exact` quality label describes its accounting calculation and factor
coverage. It does not turn a factor estimate into physical measurement, and its
input tokens may themselves have been estimated. The dashboard therefore labels
the carbon summary **Estimated CO₂e** even when the API reports `exact`.

The read-only cap-status view can compare this estimate with a configured
`YABANIN_CARBON_BUDGET_GRAMS` threshold. That comparison does not enforce a
gateway emissions quota. Water consumption and electricity in kWh are not
tracked by this report.

## Prices and data quality

The detailed view retains each amount's unit, data-quality label, source and
available notes. Null amounts remain unknown; tiny nonzero amounts must not
appear as zero merely because of display rounding. Recorded and what-if USD
rows remain separate even when both are zero or unknown.

The report includes the pricing timestamp and, when available, catalog version
and digest. Root administrators can inspect the reference catalog, preview a
pricing-pack diff and promote an accepted pack through the Rates interface.
The citation describes a current file-pricer reference, not the source used to
calculate historical request costs or necessarily the database rows used for
coverage. It does not guarantee current prices or match a provider's final invoice.

The bundled reference prices cover a limited set of models and may be outdated.
Configure current prices before relying on cost totals. Coverage notices identify
unknown usage, missing model factors and legacy cost rows; a successful API
response alone does not mean the data is complete.

For local workload scenarios without a running gateway, use the
[offline spend audit](audit.md). Its routing and cache projections remain
simulations, separate from recorded usage and invoice charges.

## Public Go estimate-only reference

`pkg/pricing.LookupEstimateRate` exposes a deterministic, embedded preview
snapshot for `image`, `audio_second`, `character`, `request`, `gb_second`,
`gCO2e`, and `tCO2e`. `CalculateEstimate` accepts whole-unit quantities and
returns integer nanodollars with checked overflow. The carbon rate is stored per
gram; the tonne rate is exactly the gram rate multiplied by 1,000,000. Returned
rates identify themselves as `pre_release_placeholder` from
`owner-authorized-placeholder-2026-12-07`; they are random illustrative values,
not researched provider prices or verified carbon-credit offers.

This Go API is explicitly estimate-only. It is isolated from token quote
lookup, the default token and unit pricers, request costing, billing, wallet
settlement, and ledger writes. Do not use these amounts for budgets, invoices,
provider configuration, or claims about market value. Unknown units return no
rate; a zero quantity is a valid zero estimate, while negative quantities and
integer overflow are errors. The normal production cost and accounting paths
remain unchanged.

## Multidimensional cost components (persistence + replay lineage)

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
predecessor's event id on the stored row (`corrects_event_id`, migration
0036): lineage is decided once at admission, a replay's dedup verdict rides
that stored binding — later predecessors with the same component id cannot
orphan or re-point an accepted correction, and a replay never re-resolves —
while a row whose reference could not be resolved (ambiguous legacy data)
refuses its exact replay fail-closed instead of guessing lineage.

Limitation: dimensional CSV import can persist bounded observation batches,
but gateway ingestion is not available. Reads do not apply correction lineage
(stored correction references are data, not applied analytics); there is no
Units & spend surface change, analytics, or budget use. The cards and tables
above therefore do not include these components, and monetary request-log
reads and writes are unchanged.

**After an uncertain CSV import:** a `500` or lost response does not establish
whether the transaction committed. Do not infer success from a later `409`:
the conflicting identity may have existed before this upload. The component
API does not return `csv_external_id`. Ask an operator with authorized,
read-only access to the selected organization to reconcile the original CSV
against `public.dimensional_components` in one consistent read snapshot. For
each row, match `org_id`, `tenant_id`, `meter`, `source_kind`, `source_ref` and
`csv_external_id`, then compare the persisted observation fields (including
quantity, event and effective times) to the intended values. Do not disable
row security to perform this check. If all rows match, the intended records
are present, not necessarily from this attempt. If none are present, verify
the current registered units before retrying the batch. If only some match or
any payload differs, resolve the discrepancy before retrying; do not delete
or overwrite the existing observation to force the import through.
