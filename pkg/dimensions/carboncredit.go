package dimensions

// A carbon-credit certificate is evidence with its own lifecycle, kept apart
// from every accounting table. Recording one proves nothing: no registry is
// consulted and no emission total moves. The record states exactly what the
// organization holds — registry, serial, vintage, an exact quantity, and,
// once retired, the digest of the retirement evidence and its instant.

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// CarbonCreditStatus is the lifecycle state of a certificate record. The
// set is closed, and the one path is recorded → retired → expired or
// revoked: a certificate that was never retired never leaves "recorded".
type CarbonCreditStatus string

const (
	// CarbonCreditRecorded means the certificate is recorded, not verified
	// against any registry.
	CarbonCreditRecorded CarbonCreditStatus = "recorded"
	// CarbonCreditRetired means a retirement is on record with its evidence
	// digest and instant.
	CarbonCreditRetired CarbonCreditStatus = "retired"
	// CarbonCreditExpired means a retired certificate reached its expiry.
	CarbonCreditExpired CarbonCreditStatus = "expired"
	// CarbonCreditRevoked means a retired certificate was revoked.
	CarbonCreditRevoked CarbonCreditStatus = "revoked"
)

var carbonCreditStatuses = map[CarbonCreditStatus]struct{}{
	CarbonCreditRecorded: {}, CarbonCreditRetired: {}, CarbonCreditExpired: {}, CarbonCreditRevoked: {},
}

// InClosedSet reports whether s is one of the defined certificate statuses.
func (s CarbonCreditStatus) InClosedSet() bool { return inClosedSet(carbonCreditStatuses, s) }

// Validate returns an error naming the closed set when s is not one of its
// statuses.
func (s CarbonCreditStatus) Validate() error {
	if !s.InClosedSet() {
		return fmt.Errorf("status must be recorded, retired, expired or revoked, got %q", string(s))
	}
	return nil
}

// CertificateRef identifies one certificate record inside an organization:
// the registry and the serial the registry issued it under.
type CertificateRef struct {
	RegistryID string `json:"registry_id"`
	Serial     string `json:"serial"`
}

// Validate checks that both identities are registry identifiers.
func (r CertificateRef) Validate() error {
	for _, f := range []struct{ kind, value string }{{"registry_id", r.RegistryID}, {"serial", r.Serial}} {
		if err := ValidateIdentifier(f.kind, f.value); err != nil {
			return err
		}
	}
	return nil
}

// CarbonCreditCertificate is one certificate record. EvidenceDigest is the
// SHA-256 of the retirement evidence and RetiredAt the instant of the
// retirement; both are set exactly once the status leaves "recorded", and
// stay as they were when a retired certificate expires or is revoked.
type CarbonCreditCertificate struct {
	CertificateRef
	Vintage        int32              `json:"vintage"`
	Quantity       Decimal            `json:"quantity"`
	EvidenceDigest string             `json:"retirement_evidence_digest,omitempty"`
	IssuedAt       time.Time          `json:"issued_at"`
	RetiredAt      *time.Time         `json:"retired_at,omitempty"`
	Status         CarbonCreditStatus `json:"status"`
}

// CertificateValidationError aggregates every validation problem of one
// certificate record so a caller fixes the whole record at once.
type CertificateValidationError struct {
	Problems []string
}

func (e *CertificateValidationError) Error() string {
	return "invalid carbon-credit certificate: " + strings.Join(e.Problems, "; ")
}

// Validate checks the record against its contract: registry identities, a
// calendar-year vintage, a positive exact quantity, a known status, and
// instants the storage carrier keeps exactly. A recorded certificate
// carries no retirement; any other status carries both the evidence digest
// and an instant no earlier than the issue.
func (c CarbonCreditCertificate) Validate() error {
	var pc problemCollector
	if err := c.CertificateRef.Validate(); err != nil {
		pc.add("%v", err)
	}
	if c.Vintage < 1 || c.Vintage > 9999 {
		pc.add("vintage must be a calendar year from 1 to 9999, got %d", c.Vintage)
	}
	if c.Quantity.digits == "" || IsZero(c.Quantity) {
		pc.add("quantity must be a positive exact decimal")
	}
	if err := c.Status.Validate(); err != nil {
		pc.add("%v", err)
	}
	if err := ValidateStoredInstant("issued_at", c.IssuedAt); err != nil {
		pc.add("%v", err)
	}
	c.validateRetirement(&pc)
	if len(pc.problems) == 0 {
		return nil
	}
	return &CertificateValidationError{Problems: pc.problems}
}

// validateRetirement checks the retirement facts against the status.
func (c CarbonCreditCertificate) validateRetirement(pc *problemCollector) {
	if c.Status == CarbonCreditRecorded {
		if c.RetiredAt != nil {
			pc.add("retired_at is set only once a certificate is retired")
		}
		if c.EvidenceDigest != "" {
			pc.add("retirement_evidence_digest is set only once a certificate is retired")
		}
		return
	}
	if err := ValidateEvidenceDigest("retirement_evidence_digest", c.EvidenceDigest); err != nil {
		pc.add("%v", err)
	}
	if c.RetiredAt == nil {
		pc.add("retired_at is required once a certificate is retired")
		return
	}
	if err := ValidateStoredInstant("retired_at", *c.RetiredAt); err != nil {
		pc.add("%v", err)
		return
	}
	if c.RetiredAt.Before(c.IssuedAt) {
		pc.add("retired_at must not precede issued_at")
	}
}

// ValidateStoredInstant refuses an instant the timestamptz carrier cannot
// keep exactly: the zero time, one outside the JSON calendar, or one with
// sub-microsecond precision, which the carrier would silently truncate.
func ValidateStoredInstant(kind string, t time.Time) error {
	if t.IsZero() {
		return fmt.Errorf("%s is required", kind)
	}
	if !JSONRepresentableInstant(t) {
		return fmt.Errorf("%s must fall in the years 0000 to 9999 of the UTC calendar", kind)
	}
	if t.Nanosecond()%1000 != 0 {
		return fmt.Errorf("%s must not carry sub-microsecond precision: the storage carrier keeps microseconds, and an instant is never truncated", kind)
	}
	return nil
}

var evidenceDigestShape = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidateEvidenceDigest refuses anything but the lowercase hex SHA-256 of
// the retirement evidence.
func ValidateEvidenceDigest(kind, digest string) error {
	if !evidenceDigestShape.MatchString(digest) {
		return fmt.Errorf("%s must be the 64-character lowercase hex SHA-256 of the retirement evidence", kind)
	}
	return nil
}

// CertificateTransitionError refuses a lifecycle step the stored status does
// not lead to.
type CertificateTransitionError struct {
	From, To CarbonCreditStatus
}

func (e *CertificateTransitionError) Error() string {
	return fmt.Sprintf("carbon-credit certificate is %q, so it cannot become %q: the lifecycle is recorded, then retired, then expired or revoked", string(e.From), string(e.To))
}

// CertificateConflictError reports a write whose identity is already stored
// with other facts: a certificate recorded again with another vintage,
// quantity or issued instant, or retired again with other evidence. Nothing
// is written.
type CertificateConflictError struct {
	Field string
}

func (e *CertificateConflictError) Error() string {
	return fmt.Sprintf("carbon-credit certificate conflict: it is already stored with a different %s; an identical write is a replay, a different one is never applied as an update", e.Field)
}

// Retire records the retirement of a recorded certificate: the digest of
// the retirement evidence and its instant. Retiring a retired certificate
// again with the same evidence is the stored record, unchanged; with other
// evidence it is a conflict.
func (c CarbonCreditCertificate) Retire(evidenceDigest string, at time.Time) (CarbonCreditCertificate, error) {
	if c.Status == CarbonCreditRetired {
		if err := c.requireSameRetirement(evidenceDigest, at); err != nil {
			return CarbonCreditCertificate{}, err
		}
		return c, nil
	}
	if c.Status != CarbonCreditRecorded {
		return CarbonCreditCertificate{}, &CertificateTransitionError{From: c.Status, To: CarbonCreditRetired}
	}
	next := c
	next.Status = CarbonCreditRetired
	next.EvidenceDigest = evidenceDigest
	next.RetiredAt = &at
	if err := next.Validate(); err != nil {
		return CarbonCreditCertificate{}, err
	}
	return next, nil
}

// requireSameRetirement reports whether a repeated retirement repeats the
// stored evidence exactly.
func (c CarbonCreditCertificate) requireSameRetirement(evidenceDigest string, at time.Time) error {
	switch {
	case c.EvidenceDigest != evidenceDigest:
		return &CertificateConflictError{Field: "retirement_evidence_digest"}
	case c.RetiredAt == nil || !c.RetiredAt.Equal(at):
		return &CertificateConflictError{Field: "retired_at"}
	}
	return nil
}

// Conclude moves a retired certificate to its terminal status, expired or
// revoked; the retirement facts stay as recorded. Concluding it again with
// the same status is the stored record, unchanged.
func (c CarbonCreditCertificate) Conclude(to CarbonCreditStatus) (CarbonCreditCertificate, error) {
	if err := to.Validate(); err != nil {
		return CarbonCreditCertificate{}, err
	}
	if c.Status == to {
		return c, nil
	}
	if c.Status != CarbonCreditRetired || to == CarbonCreditRecorded || to == CarbonCreditRetired {
		return CarbonCreditCertificate{}, &CertificateTransitionError{From: c.Status, To: to}
	}
	next := c
	next.Status = to
	return next, next.Validate()
}

// CertificateRecordDifference names the first recorded fact on which a
// replay differs from the stored certificate — vintage, quantity or the
// issued instant — or "" when the record is the same. The lifecycle is not
// compared: a certificate recorded again after it was retired is still the
// recorded certificate, and answers with its current state.
func CertificateRecordDifference(recorded, stored CarbonCreditCertificate) string {
	switch {
	case recorded.Vintage != stored.Vintage:
		return "vintage"
	case recorded.Quantity != stored.Quantity:
		return "quantity"
	case !recorded.IssuedAt.Equal(stored.IssuedAt):
		return "issued_at"
	}
	return ""
}

// ErrCertificateNotFound reports a certificate the organization has no record of.
var ErrCertificateNotFound = errors.New("carbon-credit certificate is not recorded")
