package adminstore

// Database-gated coverage for carbon-credit evidence: skipped in -short and
// serialized on the package mutex (openAdminTestPool). The container login
// bypasses RLS, so the SQL oracles here read the scoped table directly and
// the explicit store predicates are the only scope under test.

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/stretchr/testify/require"
)

// certificateCount is an independent oracle: the organization's certificate
// rows by direct SQL.
func certificateCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM carbon_credit_certificates WHERE org_id = $1::uuid`, org).Scan(&n))
	return n
}

// requireSameCertificate pins that two answers state one stored record.
// issued_at and retired_at are timestamptz columns (shipped in the baseline): the carrier keeps
// the instant and no zone, and a row read back carries the decoding client's
// location, so the instants compare by Equal and never by struct identity.
func requireSameCertificate(t *testing.T, want, got dimensions.CarbonCreditCertificate) {
	t.Helper()
	require.Equal(t, want.CertificateRef, got.CertificateRef)
	require.Equal(t, want.Vintage, got.Vintage)
	require.Equal(t, want.Quantity.String(), got.Quantity.String())
	require.Equal(t, want.EvidenceDigest, got.EvidenceDigest)
	require.Equal(t, want.Status, got.Status)
	require.True(t, want.IssuedAt.Equal(got.IssuedAt), "issued_at: want %s, got %s", want.IssuedAt, got.IssuedAt)
	require.Equal(t, want.RetiredAt == nil, got.RetiredAt == nil, "one record carries a retirement iff the other does")
	if want.RetiredAt != nil && got.RetiredAt != nil {
		require.True(t, want.RetiredAt.Equal(*got.RetiredAt), "retired_at: want %s, got %s", *want.RetiredAt, *got.RetiredAt)
	}
}

func TestCarbonCredits_RecordReplayAndLifecycle_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	org, _ := dimensionalTestOrgs(t, ctx, pool)

	recorded, err := store.RecordCarbonCreditCertificate(ctx, org, recordedVCS(t))
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditRecorded, recorded.Status)

	// Independent oracle: the stored row, read by SQL rather than the store.
	var quantity, status string
	var vintage int
	var digest, retiredAt *string
	var issuedAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT vintage, quantity_text, retirement_evidence_digest, issued_at, retired_at::text, status FROM carbon_credit_certificates WHERE org_id = $1 AND registry_id = 'vcs' AND serial = 'VCS-001-2024'`,
		org).Scan(&vintage, &quantity, &digest, &issuedAt, &retiredAt, &status))
	require.Equal(t, 2024, vintage)
	require.Equal(t, "1000", quantity)
	require.Nil(t, digest, "NULL, not the empty text")
	require.Nil(t, retiredAt)
	require.True(t, issuedAt.Equal(ledgerIssued))
	require.Equal(t, "recorded", status)

	// An exact replay is the stored record; other facts never update it.
	again, err := store.RecordCarbonCreditCertificate(ctx, org, recordedVCS(t))
	require.NoError(t, err)
	requireSameCertificate(t, recorded, again)
	other := recordedVCS(t)
	other.Quantity = mustLedgerDecimal(t, "1001")
	_, err = store.RecordCarbonCreditCertificate(ctx, org, other)
	var conflict *dimensions.CertificateConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "quantity", conflict.Field)
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, org))

	retired, err := store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditRetired, retired.Status)
	var storedRetiredAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT retirement_evidence_digest, retired_at, status FROM carbon_credit_certificates WHERE org_id = $1 AND registry_id = 'vcs' AND serial = 'VCS-001-2024'`,
		org).Scan(&digest, &storedRetiredAt, &status))
	require.Equal(t, ledgerRetirementDigest, *digest)
	require.True(t, storedRetiredAt.Equal(ledgerRetired), "the instant survives the microsecond carrier exactly: %s", storedRetiredAt)
	require.Equal(t, "retired", status)

	// Retiring it again with the same evidence is the stored record.
	replay, err := store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)
	requireSameCertificate(t, retired, replay)
	_, err = store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerOtherDigest, ledgerRetired)
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "retirement_evidence_digest", conflict.Field)

	// A certificate recorded again after its retirement answers with its
	// current lifecycle, and the lifecycle goes only forward.
	afterRetirement, err := store.RecordCarbonCreditCertificate(ctx, org, recordedVCS(t))
	require.NoError(t, err)
	requireSameCertificate(t, retired, afterRetirement)
	expired, err := store.ExpireCarbonCreditCertificate(ctx, org, ledgerRef)
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditExpired, expired.Status)
	require.Equal(t, ledgerRetirementDigest, expired.EvidenceDigest, "the retirement facts stay as recorded")
	_, err = store.RevokeCarbonCreditCertificate(ctx, org, ledgerRef)
	var transition *dimensions.CertificateTransitionError
	require.ErrorAs(t, err, &transition)
	require.Equal(t, dimensions.CarbonCreditExpired, transition.From)
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, org))
}

func TestCarbonCredits_RevokedKeepsTheRetirement_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	org, _ := dimensionalTestOrgs(t, ctx, pool)

	_, err := store.RecordCarbonCreditCertificate(ctx, org, recordedVCS(t))
	require.NoError(t, err)
	_, err = store.RevokeCarbonCreditCertificate(ctx, org, ledgerRef)
	var transition *dimensions.CertificateTransitionError
	require.ErrorAs(t, err, &transition, "a certificate that was never retired is never revoked")
	_, err = store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerIssued.Add(-time.Microsecond))
	require.ErrorContains(t, err, "retired_at must not precede issued_at")
	_, err = store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired.Add(time.Nanosecond))
	require.ErrorContains(t, err, "sub-microsecond")

	_, err = store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)
	revoked, err := store.RevokeCarbonCreditCertificate(ctx, org, ledgerRef)
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditRevoked, revoked.Status)
	var digest string
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT retirement_evidence_digest, status FROM carbon_credit_certificates WHERE org_id = $1 AND registry_id = 'vcs' AND serial = 'VCS-001-2024'`,
		org).Scan(&digest, &status))
	require.Equal(t, ledgerRetirementDigest, digest)
	require.Equal(t, "revoked", status)

	_, err = pool.Exec(ctx, `DELETE FROM carbon_credit_certificates WHERE org_id = $1`, org)
	require.ErrorContains(t, err, "never deleted", "evidence is never removed while its organization exists")
}

// TestCarbonCredits_RecordingChangesNoEmissionTotal_Integration: the
// certificate ledger is evidence apart. Recording and retiring a
// certificate leaves every recorded emission result and the derived unit
// balance exactly as they were.
func TestCarbonCredits_RecordingChangesNoEmissionTotal_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	store, pool, org, _ := newEcoPGStand(t)
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{ecoResult(t, "comp-eco-a", "0.966")}))
	before, err := store.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, "3.5", before.Quantity.String())

	// The certificate claims 1000 credits; the recorded result is untouched.
	_, err = store.RecordCarbonCreditCertificate(ctx, org, recordedVCS(t))
	require.NoError(t, err)
	_, err = store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)

	after, err := store.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, before, after, "no gross emission total or balance moves with a certificate")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, org, ecoTenant))
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, org))
}

// TestCarbonCredits_ScopeIsPinnedByTheOrganization_Integration: two
// organizations hold the same registry serial independently. A lifecycle
// step is scoped to the organization that issues it.
func TestCarbonCredits_ScopeIsPinnedByTheOrganization_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	org, other := dimensionalTestOrgs(t, ctx, pool)

	for _, scope := range []string{org, other} {
		_, err := store.RecordCarbonCreditCertificate(ctx, scope, recordedVCS(t))
		require.NoError(t, err)
	}
	_, err := store.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM carbon_credit_certificates WHERE org_id = $1 AND registry_id = 'vcs' AND serial = 'VCS-001-2024'`,
		other).Scan(&status))
	require.Equal(t, "recorded", status, "the other organization's record is untouched")

	_, err = store.ExpireCarbonCreditCertificate(ctx, other, dimensions.CertificateRef{RegistryID: "vcs", Serial: "VCS-001-2023"})
	require.ErrorIs(t, err, dimensions.ErrCertificateNotFound)
	otherRecord, err := store.RecordCarbonCreditCertificate(ctx, other, recordedVCS(t))
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditRecorded, otherRecord.Status)
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, org))
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, other))

	_, err = pool.Exec(ctx, `DELETE FROM organizations WHERE id::text = $1`, org)
	require.NoError(t, err)
	require.Zero(t, certificateCount(t, ctx, pool, org), "removing the organization also retires its certificates")
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, other))
}

// TestCarbonCredits_RunUnderTheApplicationRole_Integration: the production
// posture (yabanin_app, NOBYPASSRLS, FORCE row security) records and moves
// a certificate inside its organization, and finds nothing of another.
func TestCarbonCredits_RunUnderTheApplicationRole_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	pool := openAdminTestPool(t)
	org, other := dimensionalTestOrgs(t, ctx, pool)
	app := New(testdbPostgresApp(t), slog.Default(), nil)

	recorded, err := app.RecordCarbonCreditCertificate(ctx, org, recordedVCS(t))
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditRecorded, recorded.Status)
	retired, err := app.RetireCarbonCreditCertificate(ctx, org, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)
	require.Equal(t, dimensions.CarbonCreditRetired, retired.Status)
	_, err = app.ExpireCarbonCreditCertificate(ctx, other, ledgerRef)
	require.ErrorIs(t, err, dimensions.ErrCertificateNotFound, "row security hides the other organization's record")
	require.EqualValues(t, 1, certificateCount(t, ctx, pool, org))
	require.Zero(t, certificateCount(t, ctx, pool, other))
}
