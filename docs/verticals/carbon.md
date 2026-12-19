# Carbon estimation preset

The `carbon_brsr` library preset contains estimation and model-selection
helpers. It does not establish BRSR/CSRD compliance or produce an independently
verified emissions inventory. Its administrative handler name is `carbon`.

## Load and verify

The Apache-2.0 [`carbon_brsr.json`](../../packs/verticals/carbon_brsr.json)
profile defines the residency rules, estimates, model selection, metadata and
report. Its shipped SHA-256 is
`2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012`.
Keep it in `packs/verticals` beside the executable or set
`YABANIN_VERTICAL_ASSETS` to the absolute directory containing it.

Use `carbon.Load("", "")` to check the shipped profile, or
`carbon.Load(dir, digest)` with an absolute directory and independently trusted
lowercase SHA-256 pin for a compatible `carbon_brsr` / `GLOBAL` cost program.
`Load` returns no pack and an error if verification fails. `carbon.New()` uses
the shipped pin and returns an unavailable instance on failure. Construct a new
instance after restoring the asset; existing instances do not reread it.

Both a zero-value `carbon.Pack{}` (even if the shipped asset is present) and an
instance created by `New` with a missing asset behave as follows:

| API | Behavior |
| --- | --- |
| `ID`, `Region` | Return `carbon_brsr` and `GLOBAL`. |
| `Name`, `Description` | Return empty strings. |
| `Pack.DefaultRules`, `SetRules` | Return a zero rule; writes are ignored. |
| `Evaluate` | Denies even with override rules and reports the availability error as its reason. |
| `Transform` | Denies, returns the original context and an availability error, and leaves caller metadata unchanged. |
| `Report` | Returns nil bytes and an availability error. |
| `GetFactorChecked`, `GetBudgetChecked`, `EstimateGramsChecked` | Return a zero result and an availability error. |
| `SetFactorChecked`, `SetBudgetChecked` | Return an availability error. |
| `GetFactor`, `GetBudget`, `EstimateGrams`, `SetFactor`, `SetBudget` | Panic with the corresponding checked helper's error. |

The zero-value error is `profile.ErrUnavailable`; a missing asset wraps that
sentinel with the pack ID. Package-level `DefaultRules()` reads the shipped
asset independently and returns a zero rule if verification fails.
`EstimateTokensChecked` likewise uses the shipped asset, not a `Pack` receiver:
it returns zero with the load error on failure, and `EstimateTokens` panics with
the corresponding error. Both retry after failure and use the same cached
estimator once verification succeeds.

## Estimates and bounds

Independent `New` or `Load` calls have independent state. A value copy of a
`Pack` shares its revision (including rule overrides) and its mutable program
(including factors and budgets) with the original. A new shipped instance
starts with seven factors and no stored budgets. A missing budget defaults to
1,000 grams. The estimator divides prompt bytes by four, rounding down. For a
positive factor, estimated grams are the factor times the token count divided
by one million; a missing or zero factor yields a flat 50 grams. These values
are estimates, not measured energy or provider-reported request emissions.

The host limits the profile file to 64 KiB and each instance to 1,024 factor
records (including the seeds) and 1,024 budget records. Model keys, provider
labels and organization keys written to the stores are limited to 512 bytes
each. `Transform` charges the 1 MiB combined input limit because substitution
reads the prompt length. The maximum prompt size is `1,048,576` bytes minus
the byte lengths of `SystemPrompt`, `ModelRequested` and `OrgID`. Over-limit
writes and transforms return `profile.ErrLimit`. Standalone `EstimateTokens`
uses the length only and does not charge the transform's input limit.

An empty requested model in `Transform` uses the missing-factor fallback.
When estimated usage would exceed a budget, the transform can choose a
configured model whose factor is below 70% of the current model's factor.
For this comparison, a missing or zero current factor is treated as 50.
Among equal lowest factors it selects the lexicographically first model key.
For compatibility, remap metadata names the replacement in `original_model`.
It does not validate equivalent model quality or capabilities. It does not
hard-deny a request when no alternative exists, and the transform does not
increment a durable monthly usage ledger or reset monthly windows.
It can return `profile.ErrConcurrent` if a factor or budget update races with
the transform; no metadata is written in that case.

The report reads in-memory budget data rather than an audited, date-filtered
request history. Only an empty organization ID or `all` returns aggregate
usage; other IDs report zero. No public API increments usage. Date arguments
are labels, not filters, and report mode does not change the output. Callers
must authorize access before exposing this library report. The report carries
no compliance field or budget; `total_gco2e_grams` is a JSON number with four
decimal places. These estimates are not evidence of regulatory readiness.
An operational carbon program requires validated factors, usage
measurement, persistent accounting, model eligibility, and independent review
of the reporting methodology.

## Compatibility differences

1. Negative or non-finite factors and limits, negative token counts, and empty
   keys in `SetFactor`, `GetFactor` and `EstimateGrams` are rejected with
   `profile.ErrNumeric`. Tokens are an `int`; non-finite arithmetic results are
   also rejected. Use the `Checked` helpers to handle errors instead of panics.
2. Only positive factors are eligible for substitution; a zero factor can be
   stored but is not a candidate.
3. Equal lowest factors select the lexicographically first model key instead
   of depending on map iteration order.
4. `SetRules` copies input slices and `DefaultRules` returns copies.
5. Aggregate reports sum usage in lexicographic budget-key order rather than
   legacy map iteration order. Floating-point addition is not associative, so
   nonzero stored usage can round differently. The public carbon API cannot
   increment usage; this rounding case is tested with internally seeded records.
6. Unchanged legacy behavior: the report uses a four-decimal JSON number and
   the `status` and `data` literals `experimental` and `in_memory_estimates`.
   On remap, `original_model` names the replacement and the usage and limit
   metadata use `%.2f` formatting. Factors are keyed by model, not provider;
   budgets are keyed by organization, and `SetBudget` resets usage and days.
   A non-finite aggregate total returns no report and a `*json.MarshalerError`
   for the float64-backed `carbon.reportGrams`.

Public Go constants remain as source-compatible identifiers, not an evaluator.

## Integration status

These are library capabilities, not a complete activated administrative
workflow. `services/admin/handlers/vertical_handlers.go` answers an enable
request for the carbon vertical with an experimental status stating that no
organization assignment is persisted; the enabled-vertical list stays empty.
On the published route, enable requests for any other vertical name are
refused. Disable requests are not answered on the published route: they
fail with 400 and change nothing.
An HTTP response does not prove that traffic is passing through this pack.
The short handler name differs from the pack identifier. Gateway images and
standalone distributions ship all seven vertical assets. Each asset, including
carbon, is selectable through an operator pin in `YABANIN_VERTICAL_PACK_PINS`
with `YABANIN_VERTICAL_PACK_DIR`. Unpinned IDs use their shipped revision. A
failed selected load stops database-backed startup and names the pack ID.
Only education and legal receive chat assignments. Carbon, defense, finance,
halal and healthcare appear as library rows. Their plain adapters support
`Register`, `EnableFor` and `PreTransform` in direct Go registries. See the
[selection and assignment guide](../vertical-profiles.md#enable-a-revision).

Before using the library in an integration, verify organization isolation,
configuration persistence, gateway invocation, denial behavior, restart
behavior, and report provenance. See [residency packs](../residency-packs.md),
[policy pipelines](../pipeline.md), and [lineage](../lineage.md) for their
separate implemented contracts and limitations.
