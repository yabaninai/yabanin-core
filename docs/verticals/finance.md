# Finance review preset

The `finance_rbi` library preset contains model-list checks and sensitive-task
flags. It does not establish RBI compliance or provide a completed regulatory
approval system. Its administrative handler name is `finance`.

## Load the library preset

The Apache-2.0 policy lives in `packs/verticals/finance_rbi.json`,
a `vertical.profile.v1` asset that needs version 1 program support, not
legacy marker-only admission. `finance.New()` and
`finance.Load("", "")` read the shipped asset from `packs/verticals` beside the
executable, or from the absolute directory in `YABANIN_VERTICAL_ASSETS`. The
shipped SHA-256 is `08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f`.
Use `finance.Load(dir, digest)` for an explicitly pinned revision and an error
if verification fails. Missing or invalid assets fail closed; after repairing
an asset, create a new instance. An existing verified instance does not reread
the file. The public Go constants `ID`, `RegionName`, `PackName`, and
`Description` remain source-compatible identifiers, not an evaluator. The
host evaluates the rules and defaults from the verified profile.

## Policy and reporting

Evaluation checks the allowed jurisdictions, then the allowed model families,
then exact membership in the in-memory model list. A call-level rule override
replaces the residency settings but does not change the model list. The
blacklist is not consulted. **An empty model list allows every model** at the
membership check. The list is instance-wide, not scoped by organization.

For matching sensitive-task keywords, the transform adds
`regulatory_decision=true` and `requires_approval=true`, and records an
in-memory pending marker. It lowercases the prompt and system prompt joined
by one space, not the configured keywords. The uppercase `AML` literal
therefore does not match on its own. The transform returns the original model
and prompt without waiting for approval; a caller must implement any blocking
review workflow. The marker key is `req-` plus up to the first eight **bytes**
of the model name, so different models can share a marker.

The legacy report is **instance-wide, not a tenant report**. Both the profile's
cardinality field and the finance adapter explicitly opt in to the aggregate
count. Organization, date range, and mode do not filter the markers. The report
preserves the legacy unescaped organization and date strings, which can produce
malformed JSON. It does not query a persistent audit log or provide an
inspection-ready audit trail.

## Compatibility differences

- `SetRules` stores a copy and `Pack.DefaultRules()` returns a copy, including
  the rule slices. The legacy instance methods aliased their slices.
- A zero-value `finance.Pack{}` is unavailable; use `New` or `Load` to initialize
  it. On an unavailable instance, `ID` and `Region` remain stable, `Name` and
  `Description` are empty, `DefaultRules` returns the zero rule, and `SetRules`
  is ignored. `IsModelAllowed`, `Evaluate`, and `Transform` deny; `Transform`
  and `Report` return errors. The legacy zero value had empty rules and an
  empty allow-list that admitted every model.
- On an unavailable instance, `AddToAllowList` changes nothing (its signature
  has no error return), and a sensitive transform fails without writing
  metadata or a pending marker. The legacy zero value panicked when adding a
  member or recording a pending marker because its maps were nil.

The program host caps each state collection at 1,024 entries, model-list
entries at 512 bytes, and finance's combined prompt, system prompt, requested
model ID, and organization ID at 1 MiB before the membership check. Programs
that do not consume text bypass the text input budget; finance consumes text.
For each term tested, the host charges the byte length of the lowercased joined
text against a 16 MiB scan-work budget. Lowercasing can expand its UTF-8 byte
length. A request that needs more scan work than the remaining budget is denied
before any metadata or pending marker is written, even if it fits the input
limit. If an allow-list addition exceeds a host limit, the instance denies
admission until replaced: `AddToAllowList` cannot return the error.

## Integration status

Gateway images and standalone distributions ship all seven vertical assets.
Each asset, including finance, is selectable through an operator pin in
`YABANIN_VERTICAL_PACK_PINS` with `YABANIN_VERTICAL_PACK_DIR`. Unpinned IDs use
their shipped revision. A failed selected load stops database-backed startup
and names the pack ID. Only education and legal receive chat assignments.
Finance, carbon, defense, halal and healthcare appear as library rows. Their
plain adapters support `Register`, `EnableFor` and `PreTransform` in direct Go
registries. See the
[selection and assignment guide](../vertical-profiles.md#enable-a-revision).
The admin handler rejects activation on the current route. Legacy enable and
disable acknowledgements do not persist organization assignments, and the
enabled-vertical list remains empty.

Before using the library in an integration, verify organization isolation,
configuration persistence, gateway invocation, denial behavior, restart
behavior, and report provenance. See [residency packs](../residency-packs.md),
[policy pipelines](../pipeline.md), and [lineage](../lineage.md) for their
separate implemented contracts and limitations.
