package adminstore

// Carbon-credit evidence over the store: certificate records with their own
// lifecycle, written once and moved forward one guarded step at a time. The
// table shares nothing with the unit ledger or with any accounting table:
// recording a certificate consults no registry and moves no emission total.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// certificateColumns is the explicit SELECT list of one certificate record.
const certificateColumns = `registry_id, serial, vintage, quantity_text, retirement_evidence_digest, issued_at, retired_at, status`

// certificateInsertSQL records a certificate once, in the recorded state;
// a stored identity is left to the load that follows.
const certificateInsertSQL = `INSERT INTO carbon_credit_certificates (org_id, registry_id, serial, vintage, quantity_text, retirement_evidence_digest, issued_at, retired_at, status) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (org_id, registry_id, serial) DO NOTHING`

// certificateLoadSQL reads one certificate inside the org scope.
const certificateLoadSQL = `SELECT ` + certificateColumns + ` FROM carbon_credit_certificates WHERE org_id = $1 AND registry_id = $2 AND serial = $3`

// certificateTransitionSQL moves one certificate out of the status it was
// read in. That predicate is the guard: a concurrent step that moved it
// first leaves no row for this one to write.
const certificateTransitionSQL = `UPDATE carbon_credit_certificates SET status = $4, retirement_evidence_digest = $5, retired_at = $6 WHERE org_id = $1 AND registry_id = $2 AND serial = $3 AND status = $7`

// RecordCarbonCreditCertificate stores c as a recorded certificate of the
// organization. c must be in the recorded state: retiring it, or any later
// status, is a lifecycle step and never a recording. Recording the same
// certificate again returns the stored record with its current lifecycle
// and writes nothing; the same registry and serial with another vintage,
// quantity or issued instant is a conflict and is never applied as an
// update.
func (s *Store) RecordCarbonCreditCertificate(ctx context.Context, orgID string, c dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	if c.Status != dimensions.CarbonCreditRecorded {
		return dimensions.CarbonCreditCertificate{}, errors.New("a certificate is recorded in the recorded state; retiring it is RetireCarbonCreditCertificate")
	}
	if err := c.Validate(); err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	var stored dimensions.CarbonCreditCertificate
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		var err error
		stored, err = recordCarbonCredit(ctx, tx, org, c)
		return err
	})
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	return stored, nil
}

func recordCarbonCredit(ctx context.Context, tx auditTx, org string, c dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error) {
	quantity := decimalToText(&c.Quantity)
	tag, err := tx.Exec(ctx, certificateInsertSQL, org, c.RegistryID, c.Serial, c.Vintage, *quantity, nil, c.IssuedAt, nil, c.Status)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("store certificate (%s, %s): %w", c.RegistryID, c.Serial, err)
	}
	if tag.RowsAffected() == 1 {
		return c, nil
	}
	stored, err := loadCarbonCredit(ctx, tx, org, c.CertificateRef)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	if field := dimensions.CertificateRecordDifference(c, stored); field != "" {
		return dimensions.CarbonCreditCertificate{}, &dimensions.CertificateConflictError{Field: field}
	}
	return stored, nil
}

// RetireCarbonCreditCertificate records the retirement of a recorded
// certificate: the digest of the retirement evidence and its instant.
// Retiring it again with the same evidence returns the stored record and
// writes nothing; other evidence is a conflict. A certificate that is not
// in the recorded state — never recorded, or already expired or revoked — is
// refused by its status, and nothing is written.
func (s *Store) RetireCarbonCreditCertificate(ctx context.Context, orgID string, ref dimensions.CertificateRef, evidenceDigest string, retiredAt time.Time) (dimensions.CarbonCreditCertificate, error) {
	if err := dimensions.ValidateEvidenceDigest("retirement_evidence_digest", evidenceDigest); err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	if err := dimensions.ValidateStoredInstant("retired_at", retiredAt); err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	return s.transitionCarbonCreditCertificate(ctx, orgID, ref, func(stored dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error) {
		return stored.Retire(evidenceDigest, retiredAt)
	})
}

// ExpireCarbonCreditCertificate moves a retired certificate to expired, with
// its retirement facts as recorded. Concluding it again is the stored
// record; a certificate that is not retired is refused by its status.
func (s *Store) ExpireCarbonCreditCertificate(ctx context.Context, orgID string, ref dimensions.CertificateRef) (dimensions.CarbonCreditCertificate, error) {
	return s.transitionCarbonCreditCertificate(ctx, orgID, ref, func(stored dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error) {
		return stored.Conclude(dimensions.CarbonCreditExpired)
	})
}

// RevokeCarbonCreditCertificate moves a retired certificate to revoked, with
// its retirement facts as recorded. Concluding it again is the stored
// record; a certificate that is not retired is refused by its status.
func (s *Store) RevokeCarbonCreditCertificate(ctx context.Context, orgID string, ref dimensions.CertificateRef) (dimensions.CarbonCreditCertificate, error) {
	return s.transitionCarbonCreditCertificate(ctx, orgID, ref, func(stored dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error) {
		return stored.Conclude(dimensions.CarbonCreditRevoked)
	})
}

// transitionCarbonCreditCertificate reads the certificate inside the
// organization, applies step to the stored record and writes the successor
// under the status the record was read in.
func (s *Store) transitionCarbonCreditCertificate(ctx context.Context, orgID string, ref dimensions.CertificateRef, step func(dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error)) (dimensions.CarbonCreditCertificate, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	if err := ref.Validate(); err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	var out dimensions.CarbonCreditCertificate
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		var err error
		out, err = stepCarbonCredit(ctx, tx, org, ref, step)
		return err
	})
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	return out, nil
}

func stepCarbonCredit(ctx context.Context, tx auditTx, org string, ref dimensions.CertificateRef, step func(dimensions.CarbonCreditCertificate) (dimensions.CarbonCreditCertificate, error)) (dimensions.CarbonCreditCertificate, error) {
	stored, err := loadCarbonCredit(ctx, tx, org, ref)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	next, err := step(stored)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, err
	}
	// Every lifecycle step changes the status: an unchanged one means the
	// step repeated the stored record, and there is nothing to write.
	if next.Status == stored.Status {
		return stored, nil
	}
	tag, err := tx.Exec(ctx, certificateTransitionSQL, org, ref.RegistryID, ref.Serial,
		next.Status, textOrNil(next.EvidenceDigest), next.RetiredAt, stored.Status)
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("store certificate (%s, %s) as %s: %w", ref.RegistryID, ref.Serial, next.Status, err)
	}
	if tag.RowsAffected() != 1 {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("store certificate (%s, %s) as %s: modified %d rows", ref.RegistryID, ref.Serial, next.Status, tag.RowsAffected())
	}
	return next, nil
}

// loadCarbonCredit reads one stored record and re-admits it through the
// certificate contract, so a row that no longer parses is refused, not read.
func loadCarbonCredit(ctx context.Context, tx auditTx, org string, ref dimensions.CertificateRef) (dimensions.CarbonCreditCertificate, error) {
	var c dimensions.CarbonCreditCertificate
	var quantity, digest *string
	err := tx.QueryRow(ctx, certificateLoadSQL, org, ref.RegistryID, ref.Serial).Scan(
		&c.RegistryID, &c.Serial, &c.Vintage, &quantity, &digest, &c.IssuedAt, &c.RetiredAt, &c.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("%w: registry %q serial %q", dimensions.ErrCertificateNotFound, ref.RegistryID, ref.Serial)
	}
	if err != nil {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("load certificate (%s, %s): %w", ref.RegistryID, ref.Serial, err)
	}
	if c.Quantity, err = requiredDecimal("quantity_text", quantity); err != nil {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("stored certificate (%s, %s): %w", ref.RegistryID, ref.Serial, err)
	}
	if digest != nil {
		c.EvidenceDigest = *digest
	}
	if err := c.Validate(); err != nil {
		return dimensions.CarbonCreditCertificate{}, fmt.Errorf("stored row fails the certificate contract: %w", err)
	}
	return c, nil
}

// textOrNil is the NULL a recorded certificate stores for the retirement
// evidence it does not carry yet.
func textOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
