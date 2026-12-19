# Halal policy preset

`halal_bpjph` is the identifier of a software policy preset. Its name does
not establish BPJPH approval, halal certification, supplier certification,
or regulatory compliance. The current implementation checks configured model
metadata; it does not inspect a supplier's certificates or validate a model's
religious or legal suitability.

## Implemented behavior

The Apache-2.0 asset `packs/verticals/halal_bpjph.json` is a
`vertical.profile.v1` document with a version 1 `program`. It checks the
selected model's registered region, family and country blacklist in that
order. `GLOBAL` is a literal region, not a wildcard. The empty transform
pipeline returns the requested model, prompt and original metadata map
unchanged. The shipped program does not consume request text, so the host's
1 MiB input budget for text-consuming programs does not apply to this
passthrough. This does not remove limits imposed by callers or transports.

The shipped asset contains these defaults:

```json
{
  "allowed_jurisdictions": ["SG", "IN", "ID", "GLOBAL"],
  "allowed_model_families": ["openai", "anthropic", "google", "sovereign_sg", "open_weights"],
  "data_residency": "ID",
  "cross_border_allowed": false,
  "blacklisted_countries": []
}
```

The evaluator checks the jurisdiction list, family list, and blacklist.
It does **not** independently enforce `data_residency` or
`cross_border_allowed`. In particular, the defaults above permit registered
regions outside Indonesia; they must not be described as Indonesia-only
processing. A registered region is operator-supplied metadata, not physical
location verification.

## Load and verify

The shipped asset's SHA-256 is
`fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3`.
Place the file in `packs/verticals` beside the executable or set
`YABANIN_VERTICAL_ASSETS` to the absolute directory containing it.
`halal.New()` loads the shipped pin. Use `halal.Load("", "")` to get an
explicit verification error, or `halal.Load(dir, digest)` with an absolute
directory and an independently approved SHA-256 pin for a replacement
program with the same pack ID and region. `SetRules` changes only the
instance's in-memory rules, not its pin.

If the shipped file is missing, changed or invalid, `New()` returns an
unavailable pack: `Name()` and `Description()` return empty strings,
`(*Pack).DefaultRules()` returns a zero rule, and `SetRules` has no effect.
`Evaluate` denies even with an explicit override, `Transform` returns a
denial and an error, and `Report` returns an error. The denial reason is
`vertical pack unavailable`. There is no compiled fallback. Restore the
verified file and construct a new instance. Package-level
`halal.DefaultRules()` reads the verified shipped file on each call and
returns a zero rule if it cannot load the file.

The public Go constants `ID`, `RegionName`, `PackName`, and `Description`
remain as source-compatible identifiers. They do not implement or replace
the evaluator in the verified program.

## Compatibility differences

- `SetRules` stores a copy, and `(*Pack).DefaultRules()` returns a copy.
  Unlike the legacy pack, the slices are not aliased: changing an input slice
  after `SetRules` or a returned slice does not change future evaluation.
- A zero-value `halal.Pack{}` is unavailable and fails closed even if the
  shipped file is present. The legacy zero value operated with empty rules.
  Use `halal.New()` or `halal.Load(dir, digest)` to construct a usable pack.

## Integration status

Gateway images and standalone distributions ship all seven vertical assets.
Each asset, including halal, is selectable through an operator pin in
`YABANIN_VERTICAL_PACK_PINS` with `YABANIN_VERTICAL_PACK_DIR`. Unpinned IDs use
their shipped revision. A failed selected load stops database-backed startup
and names the pack ID. Only education and legal receive chat assignments.
Halal, carbon, defense, finance and healthcare appear as library rows. Their
plain adapters support `Register`, `EnableFor` and `PreTransform` in direct Go
registries. Go callers running a separate executable must install the verified
file where their executable can load it. See the
[selection and assignment guide](../vertical-profiles.md#enable-a-revision).

The published admin enable route recognizes `halal` but refuses activation.
Legacy acknowledgements do not persist an organization assignment, and the
admin list handler returns an empty list.

The pack's report method returns a static summary containing an `attested`
status. It ignores mode and preserves the legacy raw string format:
organization and date arguments are not escaped and can produce invalid JSON.
It does not query request history or verify suppliers. Treat it as an
implementation placeholder, not a compliance report.

For implemented residency controls, start with [residency policy packs](../residency-packs.md).
For signed request records and their limits, see [lineage](../lineage.md).
Any use of this preset requires integration tests proving the intended
organization assignment and gateway enforcement, plus independent review
of the requirements for that deployment.
