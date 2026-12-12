# SAML advisory GO-2026-6909

The Go vulnerability database previously reported a reachable finding in
`ServiceProvider.ParseResponse` in the SAML login flow. The
[GO-2026-6909 record](https://pkg.go.dev/vuln/GO-2026-6909) now identifies
`github.com/crewjam/saml v0.5.2` as the fixed version.

The selected `v0.5.2` has different behavior from the affected code described
in that record. At [upstream commit `400b0e48`](https://github.com/crewjam/saml/tree/400b0e48aad125f09de4627eae3245985c8275fc):

- `Assertion.Issuer` is a value. An omitted issuer becomes empty and fails the
  expected-issuer comparison; there is no issuer pointer to dereference.
- `validateAssertion` checks for missing `Subject`, `Conditions`, and
  `SubjectConfirmationData` before using them.
- `Subject.NameID` requires the SAML assertion namespace. A foreign or
  unqualified `NameID` does not become the login identity.

`pkg/adminauth/saml_advisory_test.go` checks these properties using
signed assertions and responses through the ACS parser and email mapping.
It also checks valid login identities, request correlation, recipient,
audience, expiry, certificate trust, and signature tampering. Historical
`v0.5.1` negative controls reproduce the foreign-namespace identity substitution
and missing-field panics. No SAML feature is disabled to obtain these results.

The historical disposition classified this exact advisory/module combination as
`NOT_AFFECTED` from November 10 through December 9, 2026. It is no longer applied.
The source scan verifies the pinned module checksum and source bytes, retains the
current scanner output, and blocks every reachable finding without exceptions.

- Module: `github.com/crewjam/saml v0.5.2`.
- Module checksum: `h1:C6Md0Q8bI5AtkYeSbnvmJAm77GnoO4HlTuOO9w9V4Sw=`.
- Complete cached module contents and security source files must match the
  recorded hashes; the emitted SAML advisory must match the local record.
- No SAML replacement, workspace, vendor directory, or `GOFLAGS` override.

Any source or module drift, malformed or incomplete scanner output, unsuccessful
scan, or reachable advisory blocks the check. This does not change the historical
preview scan record or edit the vulnerability database.

The wrapper is invoked by the source security gate. It writes the raw JSON,
stderr, their hashes, and a summary to a new directory under
`artifacts/security/go-scan-*`. This assessment does not cover container
packages, frontend dependencies, deployment settings, or release approval.
