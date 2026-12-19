# Defense screening preset

The `defense_itar` library preset contains model-list and keyword-screening
helpers. Its name does not establish ITAR authorization, export-control
classification, approved suppliers, or verified sovereign infrastructure.
Its administrative handler name is `defense`.

## Library behavior

The Apache-2.0 asset `packs/verticals/defense_itar.json` defines the defaults,
checks, screening terms, and report format. The public Go constants `ID`,
`RegionName`, `PackName`, and `Description` remain source-compatible identifiers;
they are not an evaluator. `Evaluate` checks the model region against the
jurisdiction allowlist (if nonempty), then records a violation for each exact
blacklist match. It does not check model family or pool membership.
Call-specific residency rules replace the instance rules for that evaluation.

`Transform` checks exact model names against an in-memory pool shared by all
organizations using the same pack instance. **An empty pool permits all models
at this membership check.** Populate and verify the intended pool and evaluate
residency independently.

After the membership check, `Transform` looks for case-insensitive substrings
in the prompt, not the system prompt. Each configured term counts once. Hits
add `itar_screened` and `flagged_terms` metadata without changing the prompt or
model, denying the request, or waiting for review. `ScreenPromptChecked` returns
findings in the file's term order, or an error if screening could not finish.
Keyword absence does not establish that data is uncontrolled.

The report contains the size of the operator-seeded instance pool, not a count
of request-derived records or a history of screened requests. Both report modes
return the same fields and interpolate arguments without JSON escaping, so
arbitrary argument strings can produce invalid JSON. Model metadata and a signed
routing record do not independently prove where a provider processed data.

## Loading a verified profile

`New()` loads the shipped file from `packs/verticals` beside the executable,
or from the absolute directory in `YABANIN_VERTICAL_ASSETS`. `Load("", "")`
does the same with an explicit load error. Use `Load(dir, digest)` for an
approved revision in another absolute directory. Loading a revision does not
make defense eligible for digest-based gateway assignments. Missing or altered
files do not activate fallback rules. After restoring a file, construct a new
instance; existing instances retain the result of their first load.

The program host limits the pool to 1,024 entries and each model key to
512 bytes. Pool mutators cannot return errors through their existing Go
signatures. A rejected pool update makes subsequent membership checks and
transforms deny on that instance; create a new instance and rebuild the pool
with valid entries.

For the shipped profile, `Transform` limits the combined prompt, system prompt,
requested model, and organization ID to 1 MiB before the pool check, even though
the matcher reads only the prompt. Programs without matchers or text-consuming
steps bypass that input budget. `ScreenPromptChecked` applies the 1 MiB limit to
the prompt alone. Both methods also use a 16 MiB scan-work budget that charges the
lowercased prompt's byte length for each term in the shipped matcher. Lowercasing
some characters or replacing invalid UTF-8 can increase the byte count, so input
within 1 MiB can still exhaust scan work. On either limit, `Transform` denies
with `profile.ErrLimit` and `ScreenPromptChecked` returns that error without
partial findings.

## Compatibility differences

- `SetRules` stores a copy, and `DefaultRules()` returns a copy. Unlike legacy
  instance rules, their slices do not alias the caller's input or the pack.
- A zero-value `defense.Pack{}` is unavailable even when the shipped asset is
  present. The legacy zero value had empty rules, an empty pool that admitted
  any model, and no screening. On an unavailable instance, `Name` and
  `Description` return empty strings, `DefaultRules()` returns the zero rule,
  `SetRules` is ignored, `Evaluate` and `Transform` deny, and `Report` errors.
- Adding a pool member on an unavailable instance does not panic or enable the
  instance; the addition is ignored and the instance stays unavailable. The
  legacy zero value panicked when writing to its nil pool map.
- The legacy-signature `ScreenPrompt` now panics with the underlying error if
  `ScreenPromptChecked` fails (for example, `profile.ErrLimit`), rather than
  returning a misleading nil. Use `ScreenPromptChecked` to handle those errors.

## Integration status

Gateway images and standalone distributions ship all seven vertical assets.
Each asset, including defense, is selectable through an operator pin in
`YABANIN_VERTICAL_PACK_PINS` with `YABANIN_VERTICAL_PACK_DIR`. Unpinned IDs use
their shipped revision. A failed selected load stops database-backed startup
and names the pack ID. Only education and legal receive chat assignments.
Defense, carbon, finance, halal and healthcare appear as library rows. Their
plain adapters support `Register`, `EnableFor` and `PreTransform` in direct Go
registries. See the
[selection and assignment guide](../vertical-profiles.md#enable-a-revision).

The published admin enable route, which binds `{orgID}`, refuses defense
activation with HTTP 400. Legacy mounts binding `{id}` retain enable/disable
acknowledgements without persisting organization assignments. The published
disable route returns HTTP 400, and the admin list returns an empty list.
The short handler name is `defense`, while the pack ID is `defense_itar`.

Before using the library in an integration, verify organization isolation,
configuration persistence, gateway invocation, denial behavior, restart
behavior, and report provenance. See [residency packs](../residency-packs.md),
[policy pipelines](../pipeline.md), and [lineage](../lineage.md) for their
separate implemented contracts and limitations.
