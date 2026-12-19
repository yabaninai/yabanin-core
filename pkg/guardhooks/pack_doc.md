# Guard detector packs

A detector pack adds versioned regular-expression rules to the guard runtime.
It consists of a manifest and one `detector.json` file. Loading verifies the
pack and compiles its rules; it does not activate a policy or block a request.
The public implementation is in [lifecycle.go](lifecycle.go), with manifest
validation in [pack.go](pack.go) and evaluation in [runtime.go](runtime.go).

## Pack format and limits

A v1 manifest uses `schema_version: "guardpacks.v1"` and
`runtime_api: "guardrails.v1"`. It requires nonempty `pack_id` and
`pack_version`, plus a `files` array containing relative paths and their
hexadecimal SHA-256 digests. The detector loader accepts exactly one entry,
whose path is `detector.json`.

In v1, `detector.json` contains a `detectors` array. Each rule requires nonempty
`rule_id`, `rule_version`, `category`, and `pattern` fields. Patterns must
compile with Go's `regexp` package (RE2 syntax). Detector identities include
both pack and rule versions; duplicate complete identities are rejected.

| Boundary | Limit or behavior |
| --- | --- |
| Manifest bytes | At most 1 MiB |
| General manifest file list | At most 64 entries; the detector loader further restricts this to one `detector.json` |
| `detector.json` bytes | At most 4 MiB |
| Rules per detector pack | Between 1 and 256 |
| Retained findings per evaluation | At most 10,000 across all detectors |
| Input content bytes at the evaluator | No size limit at this layer |

Both documents require one JSON value with valid Unicode and unique keys
in every object. Two spellings that resolve to the same field, such as
`pattern` and `PATTERN`, also conflict. Remove duplicate fields before
loading older packs and sign the corrected content again when applicable.
The manifest rejects unknown fields. V1 still permits extension fields
except the reserved preview fields `rules`, `weighted_digits` and `replaces_builtin`.
See [weighted digit rules](../../docs/extensions/guard-packs.md#experimental-weighted-digit-rules)
for strict preview syntax. File verification rejects duplicate or unsafe paths,
paths resolving outside the pack root, and digest mismatches. The loader
checks the bytes it compiles against the declared digest as well as performing
the initial file verification.

The findings cap limits retained output, not input size or total evaluation
work. Callers must apply suitable request limits before evaluating untrusted
content. Transport limits are separate from these pack and evaluator limits.

## Signatures and trust

Use `LoadDetectorPackWithVerifier(root, manifestBytes, verifier)` to load a
pack with an explicit signature verifier. The built-in
`NewEd25519Verifier` accepts a configured map of key IDs to Ed25519 public
keys. [packsign.go](packsign.go) also provides configuration helpers for
`<key-id>.pub` files and inline keys; public keys are raw 32-byte values
encoded as hexadecimal or standard base64.

The supported signature envelope uses version `guardpack-sig.v1`, algorithm
`ed25519`, a trusted `key_id`, and a standard-base64 signature. A declared
signature is rejected if no verifier is configured, its scheme is unsupported,
or verification fails. `LoadDetectorPack` supplies no verifier, so it rejects
signed manifests.

Unsigned v1 and preview.1 manifests remain accepted with a verifier.
[Preview.2 replacements](../../docs/extensions/guard-packs.md#reviewed-inn-12-replacement)
also require a signature for inspection. For activation, pass the trusted
verifier through `WithReplacementPins` with the approved canonical digests
before calling `LoadDetectorPackWithVerifier` or creating a lifecycle.
`NewExtendedEvaluator` rejects unapproved replacements and competing
claims. `NewEvaluator` supports isolated inspection. An unapproved
replacement in a hook produces a detector failure in every enabled mode.

Configuring trusted keys is not a requirement that every pack be signed.
A caller requiring signed packs must enforce that requirement separately.
`VerifyPack` verifies file integrity; it is not a substitute for manifest
signature verification.

Signatures cover the canonical manifest payload, including file hashes and
any `coverage` or `not_covered` declarations, but excluding the signature
envelope itself. Canonicalization uses the typed manifest representation in
[pack.go](pack.go), not the original JSON file's whitespace. The returned pack
digest identifies that canonical payload, not an archive. Verification binds
the payload to a configured public key; the operator must establish the key's
trust independently. It does not certify rule quality or prove coverage.

## Preview a signed transfer

`yb evaluate pack` previews v1, preview.1 and signed preview.2 packs
locally without staging or activation. The optional
`--previous-manifest` compares two versions with the same pack ID.

The optional digest pins are independent and each may appear only once.
`--expected-digest CURRENT_SHA256` pins the current pack.
`--expected-previous-digest PREVIOUS_SHA256` requires `--previous-manifest`
and pins the previous pack. Both flags take the lowercase SHA-256 digest of
the canonical manifest payload. Formatting changes alone do not change this digest.

Without `--trusted-key`, preview accepts only unsigned packs. With it, every
supplied pack must have a valid signature from that Ed25519 public key, given
in hexadecimal or standard base64. The signed reports include `key_id`.

For a signed comparison, obtain the public key and both digests independently
of the transferred packs and use stable, read-only copies. Replace `publisher`
with the trusted key ID.

```bash
yb evaluate pack --manifest current/manifest.json \
  --previous-manifest previous/manifest.json \
  --trusted-key "publisher=$PUBLIC_KEY" \
  --expected-digest "$CURRENT_SHA256" \
  --expected-previous-digest "$PREVIOUS_SHA256" < sample.txt
```

Invalid pin options, digest mismatches, and pack verification failures produce
no report and do not read stdin.
Preview evaluates up to 1 MiB of UTF-8 text without NUL bytes as before-request
input. The report lists matches in evaluator order with rule IDs, rule versions,
and half-open byte offsets. A comparison nests the previous report under
`previous` and sets `matches_changed` if the ordered reported matches differ.

V1 reports up to 10,000 matches per pack. Weighted preview fails without a
report above 10,000 candidates per rule or 10,000 matches per pack.
`at_finding_limit` is true at 10,000 reported matches, even if there are no
more matches. `comparison_at_limit` is true when either report is at that limit.

## Inputs and evaluation

An `Invocation` requires a context, `Version: RuntimeVersion`, a `before` or
`after` phase, and a content kind. `text` selects `Text`, `arguments` selects
`Arguments`, and `result` selects `Result`. Arguments and results are evaluated
as strings; the regular-expression loader does not parse them as JSON or
execute their contents. Finding spans are byte offsets into the selected
content.

`NewExtendedEvaluator` combines built-in detectors and additional pack
rules. The resulting evaluator sorts detectors by pack ID, rule ID, and rule
version; built-in detectors do not have guaranteed priority over pack rules.
Detection returns findings without applying a blocking or redaction action.
Policy application is a separate step. Detector errors are returned rather
than converted into a successful allow result.

The built-in text behavior is pinned by
[inputs_matrix_test.go](inputs_matrix_test.go). Its cases cover Russian
identifiers, email and phone patterns, payment-card checks, secret-shaped
strings, and selected prompt-injection patterns. These are specific tested
patterns, not comprehensive detection of every identifier or attack.

- Empty input produces no built-in findings. Custom rules can have different
  behavior, including patterns that match empty strings.
- Invalid UTF-8 and binary bytes are not rejected at this boundary. A finding
  still depends on a matching pattern; there is no binary-format decoder.
- No Unicode normalization is applied. Canonically equivalent strings can
  produce different findings; the tests include composed and decomposed text.
- The tests pin repeatable built-in results and behavior on oversized input.
  They do not establish determinism for arbitrary custom Go detector
  implementations or a universal resource bound.

## Coverage declarations

Use the approved public key and canonical digest to inspect a single signed
pack offline. Obtain both independently of the transferred files.

```bash
yb evaluate pack --manifest current/manifest.json --coverage \
  --trusted-key "publisher=$PUBLIC_KEY" --expected-digest "$CURRENT_SHA256"
```

The command verifies the signature, digest, declared files and detector rules.
It prints the pack ID, version, key ID, digest and eight ordered scenario rows.
The `reason` field carries the publisher's explanation for `partial` and
`not_covered` and is empty otherwise. This mode reads no sample, performs no
activation and accepts no previous manifest or previous digest.

Coverage metadata is optional and implemented today. A `coverage` entry
contains `rule_id`, `ev_ids`, and `evidence_test`. Scenario identifiers come
from the package's closed `EV-A01` through `EV-A08` registry. Loading checks
that each declared coverage rule exists in the pack. Manifest decoding checks
field shape, supported scenario IDs, and duplicate declarations. Each coverage
block is limited to 64 entries; rule IDs are limited to 128 bytes and evidence
references to 256 bytes.

An optional `not_covered` entry contains `ev_id`, a `state` of `partial` or
`not_covered`, and a nonempty `reason` of at most 256 bytes. This block is also
limited to 64 entries. A manifest cannot both claim coverage and declare
partial or absent coverage for the same scenario.

`CoverageStateFor` and `CoverageStates` report what the manifest declares:
`covered`, `partial`, `not_covered`, or `unknown`. An omitted scenario is
`unknown`. These methods also work on unsigned manifests and do not themselves
verify signatures. An `evidence_test` value is a reference supplied by the pack
author; loading does not locate or run that test. A declaration is therefore
not a measured protection guarantee or an OWASP certification.

See [coverage.go](coverage.go), [notcovered.go](notcovered.go),
[coverage_verify_test.go](coverage_verify_test.go), and
[coverage_states_test.go](coverage_states_test.go) for validation and state
semantics. Signature and loading regressions are in
[packsign_test.go](packsign_test.go) and [lifecycle_test.go](lifecycle_test.go).
