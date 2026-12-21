package dimensions

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Digests are sha256sum of three evidence strings, not values this package
// computes.
const (
	retirementDigest = "6b3e62f73b623e2165b99b56594fec5953b530ac4565667fce10c25ec636548b"
	otherDigest      = "5af46cbde5b4addfaa898e0c224bdfa22ecb8c0f92f7b6d646f69a0eccb8eb92"
)

var (
	issuedInstant  = time.Date(2026, time.March, 1, 9, 30, 0, 0, time.UTC)
	retiredInstant = time.Date(2026, time.June, 15, 12, 0, 0, 500000, time.UTC)
)

// recordedCertificate is a recorded certificate: 1000 credits of vintage
// 2024 issued by one registry, no retirement on record.
func recordedCertificate() CarbonCreditCertificate {
	return CarbonCreditCertificate{
		CertificateRef: CertificateRef{RegistryID: "vcs", Serial: "VCS-001-2024"},
		Vintage:        2024, Quantity: mustParseDecimal("1000"),
		IssuedAt: issuedInstant, Status: CarbonCreditRecorded,
	}
}

func retiredCertificate(t *testing.T) CarbonCreditCertificate {
	t.Helper()
	c, err := recordedCertificate().Retire(retirementDigest, retiredInstant)
	require.NoError(t, err)
	return c
}

func TestCarbonCreditStatus_ClosedSet(t *testing.T) {
	for _, s := range []CarbonCreditStatus{CarbonCreditRecorded, CarbonCreditRetired, CarbonCreditExpired, CarbonCreditRevoked} {
		require.True(t, s.InClosedSet(), string(s))
		require.NoError(t, s.Validate())
	}
	require.False(t, CarbonCreditStatus("verified").InClosedSet())
	require.ErrorContains(t, CarbonCreditStatus("verified").Validate(), `status must be recorded, retired, expired or revoked, got "verified"`)
}

func TestCarbonCreditCertificate_Validate(t *testing.T) {
	require.NoError(t, recordedCertificate().Validate())
	require.NoError(t, retiredCertificate(t).Validate())

	for name, tc := range map[string]struct {
		change func(*CarbonCreditCertificate)
		want   string
	}{
		"no registry":            {func(c *CarbonCreditCertificate) { c.RegistryID = "" }, "registry_id is required"},
		"no serial":              {func(c *CarbonCreditCertificate) { c.Serial = "" }, "serial is required"},
		"vintage zero":           {func(c *CarbonCreditCertificate) { c.Vintage = 0 }, "vintage must be a calendar year from 1 to 9999, got 0"},
		"vintage beyond a year":  {func(c *CarbonCreditCertificate) { c.Vintage = 10000 }, "vintage must be a calendar year from 1 to 9999, got 10000"},
		"zero quantity":          {func(c *CarbonCreditCertificate) { c.Quantity = mustParseDecimal("0") }, "quantity must be a positive exact decimal"},
		"never-set quantity":     {func(c *CarbonCreditCertificate) { c.Quantity = Decimal{} }, "quantity must be a positive exact decimal"},
		"unknown status":         {func(c *CarbonCreditCertificate) { c.Status = "verified" }, `got "verified"`},
		"no issued instant":      {func(c *CarbonCreditCertificate) { c.IssuedAt = time.Time{} }, "issued_at is required"},
		"retired while recorded": {func(c *CarbonCreditCertificate) { c.RetiredAt = &retiredInstant }, "retired_at is set only once a certificate is retired"},
		"digest while recorded":  {func(c *CarbonCreditCertificate) { c.EvidenceDigest = retirementDigest }, "retirement_evidence_digest is set only once a certificate is retired"},
	} {
		c := recordedCertificate()
		tc.change(&c)
		var invalid *CertificateValidationError
		require.ErrorContains(t, c.Validate(), tc.want, name)
		require.ErrorAs(t, c.Validate(), &invalid, name)
	}

	// Every problem at once, so a caller fixes the whole record in one pass.
	broken := recordedCertificate()
	broken.Vintage, broken.Quantity = 0, Decimal{}
	var invalid *CertificateValidationError
	require.ErrorAs(t, broken.Validate(), &invalid)
	require.Len(t, invalid.Problems, 2)
	require.Equal(t, "invalid carbon-credit certificate: vintage must be a calendar year from 1 to 9999, got 0; quantity must be a positive exact decimal", invalid.Error())
}

// TestCarbonCreditCertificate_RetirementFacts: a non-recorded certificate
// carries a well-formed digest and an instant no earlier than the issue.
func TestCarbonCreditCertificate_RetirementFacts(t *testing.T) {
	beforeIssue := issuedInstant.Add(-time.Second)
	for name, tc := range map[string]struct {
		change func(*CarbonCreditCertificate)
		want   string
	}{
		"no digest": {func(c *CarbonCreditCertificate) { c.EvidenceDigest = "" }, "retirement_evidence_digest must be the 64-character lowercase hex SHA-256"},
		"upper-case digest": {func(c *CarbonCreditCertificate) {
			c.EvidenceDigest = "6B3E62F73B623E2165B99B56594FEC5953B530AC4565667FCE10C25EC636548B"
		}, "retirement_evidence_digest must be the 64-character lowercase hex SHA-256"},
		"short digest":          {func(c *CarbonCreditCertificate) { c.EvidenceDigest = retirementDigest[:63] }, "retirement_evidence_digest must be the 64-character lowercase hex SHA-256"},
		"no retirement instant": {func(c *CarbonCreditCertificate) { c.RetiredAt = nil }, "retired_at is required once a certificate is retired"},
		"before the issue":      {func(c *CarbonCreditCertificate) { c.RetiredAt = &beforeIssue }, "retired_at must not precede issued_at"},
	} {
		c := retiredCertificate(t)
		tc.change(&c)
		require.ErrorContains(t, c.Validate(), tc.want, name)
	}
	atIssue := issuedInstant
	c := retiredCertificate(t)
	c.RetiredAt = &atIssue
	require.NoError(t, c.Validate(), "the issue instant itself is a valid retirement instant")
}

// TestValidateStoredInstant: the carrier keeps microseconds; an instant
// finer than that is refused, never truncated.
func TestValidateStoredInstant(t *testing.T) {
	require.NoError(t, ValidateStoredInstant("issued_at", issuedInstant))
	require.NoError(t, ValidateStoredInstant("issued_at", retiredInstant))
	require.ErrorContains(t, ValidateStoredInstant("issued_at", retiredInstant.Add(time.Nanosecond)), "issued_at must not carry sub-microsecond precision")
	require.ErrorContains(t, ValidateStoredInstant("issued_at", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)), "issued_at must fall in the years 0000 to 9999")
	require.ErrorContains(t, ValidateStoredInstant("issued_at", time.Time{}), "issued_at is required")
}

// TestCarbonCreditCertificate_Retire: the one step from recorded, exact on
// replay and a conflict on other evidence; no later status retires again.
func TestCarbonCreditCertificate_Retire(t *testing.T) {
	retired, err := recordedCertificate().Retire(retirementDigest, retiredInstant)
	require.NoError(t, err)
	require.Equal(t, CarbonCreditRetired, retired.Status)
	require.Equal(t, retirementDigest, retired.EvidenceDigest)
	require.Equal(t, &retiredInstant, retired.RetiredAt)
	require.Equal(t, mustParseDecimal("1000"), retired.Quantity, "the recorded facts stay")

	replay, err := retired.Retire(retirementDigest, retiredInstant)
	require.NoError(t, err)
	require.Equal(t, retired, replay, "the same retirement is the stored record")

	other := retiredInstant.Add(time.Second)
	_, err = retired.Retire(otherDigest, retiredInstant)
	var conflict *CertificateConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "retirement_evidence_digest", conflict.Field)
	_, err = retired.Retire(retirementDigest, other)
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "retired_at", conflict.Field)

	for _, status := range []CarbonCreditStatus{CarbonCreditExpired, CarbonCreditRevoked} {
		done := retired
		done.Status = status
		_, err := done.Retire(retirementDigest, retiredInstant)
		var transition *CertificateTransitionError
		require.ErrorAs(t, err, &transition, string(status))
		require.Equal(t, CarbonCreditStatus(status), transition.From)
	}

	_, err = recordedCertificate().Retire("not-a-digest", retiredInstant)
	require.ErrorContains(t, err, "retirement_evidence_digest must be the 64-character lowercase hex SHA-256")
	early := issuedInstant.Add(-time.Second)
	_, err = recordedCertificate().Retire(retirementDigest, early)
	require.ErrorContains(t, err, "retired_at must not precede issued_at")
}

// TestCarbonCreditCertificate_Conclude: a retired certificate expires or is
// revoked with its retirement facts intact; nothing else concludes.
func TestCarbonCreditCertificate_Conclude(t *testing.T) {
	for _, to := range []CarbonCreditStatus{CarbonCreditExpired, CarbonCreditRevoked} {
		done, err := retiredCertificate(t).Conclude(to)
		require.NoError(t, err, string(to))
		require.Equal(t, to, done.Status)
		require.Equal(t, retirementDigest, done.EvidenceDigest)
		require.Equal(t, &retiredInstant, done.RetiredAt)

		again, err := done.Conclude(to)
		require.NoError(t, err, string(to))
		require.Equal(t, done, again, "the same conclusion is the stored record")

		_, err = done.Conclude(CarbonCreditRetired)
		var transition *CertificateTransitionError
		require.ErrorAs(t, err, &transition, string(to))
	}
	for name, c := range map[string]CarbonCreditCertificate{
		"never retired":  recordedCertificate(),
		"expired":        {CertificateRef: CertificateRef{RegistryID: "vcs", Serial: "VCS-001-2024"}, Vintage: 2024, Quantity: mustParseDecimal("1000"), EvidenceDigest: retirementDigest, IssuedAt: issuedInstant, RetiredAt: &retiredInstant, Status: CarbonCreditExpired},
		"never recorded": {},
	} {
		_, err := c.Conclude(CarbonCreditRevoked)
		var transition *CertificateTransitionError
		require.ErrorAs(t, err, &transition, name)
	}
	_, err := retiredCertificate(t).Conclude("verified")
	require.ErrorContains(t, err, `status must be recorded, retired, expired or revoked, got "verified"`)
}

// TestCertificateRecordDifference: the recorded facts are compared, the
// lifecycle is not — a certificate recorded again after its retirement is
// the same record.
func TestCertificateRecordDifference(t *testing.T) {
	recorded := recordedCertificate()
	require.Empty(t, CertificateRecordDifference(recorded, recorded))
	require.Empty(t, CertificateRecordDifference(recorded, retiredCertificate(t)))

	otherVintage := recorded
	otherVintage.Vintage = 2025
	require.Equal(t, "vintage", CertificateRecordDifference(otherVintage, recorded))
	otherQuantity := recorded
	otherQuantity.Quantity = mustParseDecimal("1001")
	require.Equal(t, "quantity", CertificateRecordDifference(otherQuantity, recorded))
	otherIssue := recorded
	otherIssue.IssuedAt = issuedInstant.Add(time.Microsecond)
	require.Equal(t, "issued_at", CertificateRecordDifference(otherIssue, recorded))

	require.Empty(t, CertificateRecordDifference(recorded, mustUnmarshalCertificate(t, mustMarshal(t, recorded))),
		"a JSON roundtrip of the recorded facts is the same record")
}

// mustUnmarshalCertificate decodes through the JSON contract.
func mustUnmarshalCertificate(t *testing.T, raw []byte) CarbonCreditCertificate {
	t.Helper()
	var c CarbonCreditCertificate
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("unmarshal certificate: %v", err)
	}
	return c
}

// TestCarbonCreditCertificate_WireShape: the record travels as exact text
// and RFC 3339 instants; a recorded certificate names no retirement.
func TestCarbonCreditCertificate_WireShape(t *testing.T) {
	require.JSONEq(t, `{"registry_id":"vcs","serial":"VCS-001-2024","vintage":2024,"quantity":"1000",
		"issued_at":"2026-03-01T09:30:00Z","status":"recorded"}`, string(mustMarshal(t, recordedCertificate())))
	require.JSONEq(t, `{"registry_id":"vcs","serial":"VCS-001-2024","vintage":2024,"quantity":"1000",
		"retirement_evidence_digest":"`+retirementDigest+`","issued_at":"2026-03-01T09:30:00Z",
		"retired_at":"2026-06-15T12:00:00.0005Z","status":"retired"}`, string(mustMarshal(t, retiredCertificate(t))))
}
