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
unchanged for inputs within the host's 1 MiB combined limit on prompt,
system prompt, requested model and organization ID. Above that limit the
host returns a denial and an error, even for an empty pipeline.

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
program with the same pack ID and region. `Digest()` returns the bound pin;
`SetRules` changes only the instance's in-memory rules, not its pin.

If the shipped file is missing, changed or invalid, `New()` returns a pack
with an empty digest. Evaluation and transformation deny with
`vertical pack unavailable`, and reporting returns an error. There is no
compiled fallback. Restore the verified file and construct a new instance.

## Integration status

The administrative vertical handlers are scaffolding: enable/disable handlers
return an acknowledgement without persisting an organization assignment, and
the list handler returns an empty list. The enable handler accepts the short
name `halal`, whereas the pack identifier is `halal_bpjph`. A successful HTTP
response from that handler does not prove activation or request enforcement.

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
