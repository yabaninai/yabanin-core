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
review those instructions, including the `phi` matcher used by the Go helpers.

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

- `SetRules` and the pack's `DefaultRules` now copy slices; the legacy pack
  aliased the caller's and returned slices. An explicit evaluation override
  still replaces the instance rules for that call.
- A zero-value `health.Pack{}` is unavailable and fails closed. The legacy
  zero value had empty rules and no patterns.
- `ID`, `RegionName`, `PackName`, and `Description` remain source-compatible
  Go constants. They are identifiers, not an evaluator or a fallback policy.
- Resource bounds and mandatory residual checking can reject inputs that the
  legacy implementation accepted.

## Integration status

This migration changes the library, not the gateway assignment set. The
gateway does not support selecting or assigning `healthcare_phi` by digest.
The administrative handler name `healthcare` is not the pack identifier, and
an administrative HTTP acknowledgement is not evidence of enforcement.

Before using the library in an integration, verify organization isolation,
configuration persistence, gateway invocation, denial behavior, restart
behavior, and report provenance. See [residency packs](../residency-packs.md),
[policy pipelines](../pipeline.md), and [lineage](../lineage.md) for their
separate implemented contracts and limitations.
