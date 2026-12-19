# Healthcare pattern-redaction preset

The `healthcare_phi` library preset provides a limited pattern detector and
redactor. It does not establish HIPAA, DPDP, or PDPA compliance, de-identify
all health information, or guarantee that protected information cannot leave
the deployment. Its administrative handler name is `healthcare`.

## Current implementation

The Apache-2.0 file `packs/verticals/healthcare_phi.json` supplies the
RE2 patterns, residency defaults, and report fields. The shipped file's
SHA-256 is `82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767`.

`health.New()` loads the shipped file from `packs/verticals` beside the
executable, or from the absolute directory in `YABANIN_VERTICAL_ASSETS`.
Use `health.Load("", "")` to receive a verification error for the shipped
file, or `health.Load(dir, digest)` to select an approved revision with an
absolute directory and its independently verified lowercase SHA-256. A
missing file, modified bytes under the same pin, or incorrect pack identity
fails verification. `Load` returns no pack on failure; `New` returns an
unavailable pack that denies evaluation and transformation and cannot emit
a report. Construct a new instance after correcting the file; existing
instances do not reload it. A new pin authorizes different instructions;
review those instructions. Both constructors require exactly one `redact` step
using the Go helpers' `phi` matcher and a `mandatory` transform effect. A
binding mismatch is reported as `profile.ErrInvalid`.

The transform rewrites only the prompt. It applies the five rules in file
order to progressively rewritten text, so an earlier replacement can remove
text a later rule would have matched. On success, `phi_detected` and `phi_types`
describe matches in the **original** prompt; `prompt_redacted` is set to `true`
when there were findings. These keys are written into the caller's metadata
map when present. A clean prompt leaves metadata unchanged. A match by itself
does not deny the request, and there is no `strict_mode` switch. A mandatory
residual match denies the request without releasing text or partial metadata.

### Resource bounds and Go helpers

- **Input:** up to 1 MiB total across the prompt, system prompt, requested
  model, and organization ID for `Transform`. The system prompt counts toward
  this bound but is not scanned. Direct text helpers count only their input.
- **Work:** up to 16 MiB of charged scan and rewrite work per call. Scans,
  repeated search suffixes, rewritten bytes, and residual checks draw from
  this shared budget; rewritten text is itself capped at 1 MiB.
- **Spans:** up to 4,096 matches processed per call, shared by detection and
  rewrite passes. This is not a guarantee that 4,096 original findings fit;
  the scan budget or a second pass can exhaust the available work sooner.

Use `DetectPHIChecked(text)` and `RedactPHIChecked(text)` to handle errors.
They return no partial findings or rewritten text, for example on
`profile.ErrLimit` or an unavailable instance. The rewrite helper also checks
for residual matches (`profile.ErrRedaction`). The legacy `DetectPHI` and
`RedactPHI` signatures instead panic with the underlying error on failure;
they do not return a result that could be mistaken for clean text. A finding's
legacy `Sanitized` flag is not evidence that its matched text was rewritten.

Pattern matching can miss sensitive information or redact harmless text.
This transform does not establish complete coverage of system messages,
attachments, tool payloads, streamed output, logs, or every language. Test
those surfaces separately before sending any sensitive workload.

The report method returns fixed zero redaction and violation counts rather
than querying an audit store. Those zeros are placeholders, not evidence of
clean traffic. The report preserves legacy unescaped string arguments; do not
assume it is valid JSON for arbitrary input. Use measured detection outcomes
and verified request history for operational review.

## Compatibility differences

- `phi_types` lists distinct types in deterministic first-finding order,
  replacing the legacy unspecified Go map order. For example, an email
  finding followed by a diagnosis finding emits `email,diagnosis`.
- `SetRules` and the pack's `DefaultRules` now copy slices; the legacy pack
  aliased the caller's and returned slices. An explicit evaluation override
  still replaces the instance rules for that call on an available pack.
- Construct independent packs with `New` or `Load` instead of copying a `Pack`
  value: copies share the rule revision and mutable program state.
- `ID`, `RegionName`, `PackName`, and `Description` remain source-compatible
  Go constants. They are identifiers, not an evaluator or a fallback policy.
- Resource bounds and mandatory residual checking can reject inputs that the
  legacy implementation accepted.

### Unavailable packs

A zero-value `health.Pack{}` and a `health.New()` instance whose asset was
missing are both unavailable. The legacy zero value returned constant display
text, accepted `SetRules`, and had no detection patterns. With a missing file,
either form of `health.Load` returns a nil pack and an error that matches
`profile.ErrUnavailable`; there is no instance to use.

| API | Zero-value or unavailable `New()` instance |
| --- | --- |
| `ID`, `Region` | Still return `healthcare_phi` and `GLOBAL`. |
| `Name`, `Description` | Return empty strings. |
| Pack method `DefaultRules` | Returns a zero-valued `policy.ResidencyRule`. |
| `SetRules` | Has no effect; it cannot make the pack available. |
| `Evaluate` | Denies even with an explicit override. The decision contains the pack ID, region, and `profile.ErrUnavailable` message, with no rule violations. |
| `Transform` | Preserves the context and denies with the `profile.ErrUnavailable` message and an error. It returns no prompt, model, or metadata and leaves input metadata unchanged. |
| `Report` | Returns nil bytes and an error. |
| `DetectPHI`, `RedactPHI` | Panic with the underlying error. |
| `DetectPHIChecked` | Returns nil findings and an error. |
| `RedactPHIChecked` | Returns an empty string, nil findings, and an error. |

The errors above match `profile.ErrUnavailable` for a zero-value pack or a
missing asset. Package-level `health.DefaultRules()` loads the shipped file
independently: it returns the shipped defaults if verified, or a zero-valued
`health.ResidencyRule` if the file cannot be loaded. It no longer returns
compiled-in defaults.

## Integration status

Gateway images and standalone distributions ship all seven vertical assets.
Each asset, including healthcare, is selectable through an operator pin in
`YABANIN_VERTICAL_PACK_PINS` with `YABANIN_VERTICAL_PACK_DIR`. Unpinned IDs use
their shipped revision. A failed selected load stops database-backed startup
and names the pack ID. Only education and legal receive chat assignments.
Healthcare, carbon, defense, finance and halal appear as library rows. Their
plain adapters support `Register`, `EnableFor` and `PreTransform` in direct Go
registries. See the
[selection and assignment guide](../vertical-profiles.md#enable-a-revision).
The generic `yb evaluate vertical` command applies the profile host's validation.
The healthcare adapter also applies its helper-binding check during loading.
The administrative handler name `healthcare` is not the pack identifier, and
an administrative HTTP acknowledgement is not evidence of enforcement.

Before using the library in an integration, verify organization isolation,
configuration persistence, gateway invocation, denial behavior, restart
behavior, and report provenance. See [residency packs](../residency-packs.md),
[policy pipelines](../pipeline.md), and [lineage](../lineage.md) for their
separate implemented contracts and limitations.
