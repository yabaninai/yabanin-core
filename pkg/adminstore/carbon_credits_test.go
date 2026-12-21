package adminstore

// The carbon-credit store paths run against the tx doubles with the rules
// of the method suite: scope predicates are statement text, a statement
// binds as many arguments as its highest placeholder, and each row the
// database would return is a hand-written fake.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// The digests are sha256sum of two evidence strings; the instants are frozen.
const (
	ledgerRetirementDigest = "6b3e62f73b623e2165b99b56594fec5953b530ac4565667fce10c25ec636548b"
	ledgerOtherDigest      = "5af46cbde5b4addfaa898e0c224bdfa22ecb8c0f92f7b6d646f69a0eccb8eb92"
)

var (
	ledgerIssued  = time.Date(2026, time.March, 1, 9, 30, 0, 0, time.UTC)
	ledgerRetired = time.Date(2026, time.June, 15, 12, 0, 0, 500000, time.UTC)
	ledgerRef     = dimensions.CertificateRef{RegistryID: "vcs", Serial: "VCS-001-2024"}
)

// recordedVCS is the certificate as it is recorded: 1000 credits of
// vintage 2024, no retirement on record.
func recordedVCS(t *testing.T) dimensions.CarbonCreditCertificate {
	t.Helper()
	return dimensions.CarbonCreditCertificate{
		CertificateRef: ledgerRef, Vintage: 2024, Quantity: mustLedgerDecimal(t, "1000"),
		IssuedAt: ledgerIssued, Status: dimensions.CarbonCreditRecorded,
	}
}

// storedVCSRow is the stored certificate in certificateColumns order; a
// recorded one carries NULL cells for the retirement facts.
func storedVCSRow(vintage int32, quantity string, status dimensions.CarbonCreditStatus, digest string, retiredAt *time.Time) []any {
	var digestCell any
	if digest != "" {
		digestCell = digest
	}
	var retiredCell any
	if retiredAt != nil {
		retiredCell = *retiredAt
	}
	return []any{"vcs", "VCS-001-2024", vintage, quantity, digestCell, ledgerIssued, retiredCell, string(status)}
}

// carbonCreditStand is the database posture of one certificate operation.
type carbonCreditStand struct {
	// stored answers the certificate load; nil answers "not recorded".
	stored []any
	// recordTaken makes the recording INSERT skip as when the identity is stored.
	recordTaken bool
	// stepSkipped makes the lifecycle UPDATE report that it touched no row.
	stepSkipped bool
	// queries are the statements read through QueryRow, in call order.
	queries []sqlCall
}

func (w *carbonCreditStand) exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql == dimensionaIsolationExec {
		return pgconn.NewCommandTag("SET 1"), nil
	}
	if err := arityRefusal(sql, args); err != nil {
		return pgconn.CommandTag{}, err
	}
	switch {
	case sql == certificateInsertSQL:
		// An INSERT has no predicate: the organization is its first column.
		if !strings.HasPrefix(sql, "INSERT INTO carbon_credit_certificates (org_id, registry_id, serial,") || args[0] != ledgerOrg {
			return pgconn.CommandTag{}, errors.New("the recording does not scope the organization first")
		}
		return pgconn.NewCommandTag(fmt.Sprintf("INSERT %d", oneUnless(w.recordTaken))), nil
	case strings.HasPrefix(sql, "UPDATE carbon_credit_certificates"):
		if err := scopeRefusal(sql, args, false); err != nil {
			return pgconn.CommandTag{}, err
		}
		if !strings.HasSuffix(sql, "AND status = $7") {
			return pgconn.CommandTag{}, errors.New("the lifecycle step is not guarded by the status it was read in")
		}
		return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", oneUnless(w.stepSkipped))), nil
	}
	return pgconn.CommandTag{}, fmt.Errorf("unexpected exec: %s", sql)
}

func (w *carbonCreditStand) queryRow(_ context.Context, sql string, args ...any) pgx.Row {
	w.queries = append(w.queries, sqlCall{sql: sql, args: args})
	if err := arityRefusal(sql, args); err != nil {
		return &mockPGXRow{err: err}
	}
	if sql != certificateLoadSQL {
		return &mockPGXRow{err: fmt.Errorf("unexpected query: %s", sql)}
	}
	if err := scopeRefusal(sql, args, false); err != nil {
		return &mockPGXRow{err: err}
	}
	if !strings.Contains(sql, "WHERE org_id = $1 AND registry_id = $2 AND serial = $3") || args[1] != ledgerRef.RegistryID || args[2] != ledgerRef.Serial {
		return &mockPGXRow{err: fmt.Errorf("the certificate load does not name the full identity: %s %v", sql, args)}
	}
	if w.stored == nil {
		return &mockPGXRow{err: pgx.ErrNoRows}
	}
	return &ledgerRowFake{row: w.stored}
}

func newCarbonCreditStore(t *testing.T, w *carbonCreditStand) (*Store, *policyTxDouble) {
	t.Helper()
	return ledgerStore(w.exec, w.queryRow, nil)
}

// stepExecs returns the lifecycle UPDATEs the tx recorded.
func stepExecs(tx *policyTxDouble) []policyExecRecord {
	return methodExecs(tx, "UPDATE carbon_credit_certificates")
}

// requireGuardedStep pins the one lifecycle UPDATE: the organization, the
// full identity, the successor status, the retirement facts it carries and
// the status the row was guarded by.
func requireGuardedStep(t *testing.T, steps []policyExecRecord, to dimensions.CarbonCreditStatus, digest string, retiredAt time.Time, from dimensions.CarbonCreditStatus) {
	t.Helper()
	require.Len(t, steps, 1)
	args := steps[0].args
	require.Equal(t, []any{ledgerOrg, "vcs", "VCS-001-2024", to}, args[:4])
	require.Equal(t, digest, *args[4].(*string))
	require.True(t, retiredAt.Equal(*args[5].(*time.Time)), "the retirement instant is bound exactly")
	require.Equal(t, from, args[6])
}

func TestStore_RecordCarbonCreditCertificate_StoresTheRecordedCertificate(t *testing.T) {
	w := &carbonCreditStand{}
	store, tx := newCarbonCreditStore(t, w)

	stored, err := store.RecordCarbonCreditCertificate(context.Background(), "{"+ledgerOrg+"}", recordedVCS(t))
	require.NoError(t, err)
	require.Equal(t, recordedVCS(t), stored)
	require.True(t, tx.committed, "a braced organization id is the same identity")
	require.Empty(t, w.queries, "a fresh certificate is stored without a read")

	inserts := methodExecs(tx, "INSERT INTO carbon_credit_certificates")
	require.Len(t, inserts, 1)
	require.Equal(t, []any{ledgerOrg, "vcs", "VCS-001-2024", int32(2024), "1000", nil, ledgerIssued, nil, dimensions.CarbonCreditRecorded}, inserts[0].args)
	require.Contains(t, inserts[0].sql, "ON CONFLICT (org_id, registry_id, serial) DO NOTHING")
}

// TestStore_RecordCarbonCreditCertificate_ReplayAnswersWithTheStoredLifecycle:
// the same certificate recorded again is the stored record, whatever its
// lifecycle now is; the identity under other recorded facts is a conflict
// and is never applied as an update.
func TestStore_RecordCarbonCreditCertificate_ReplayAnswersWithTheStoredLifecycle(t *testing.T) {
	for name, tc := range map[string]struct {
		stored   []any
		conflict string
	}{
		"recorded again":         {storedVCSRow(2024, "1000", dimensions.CarbonCreditRecorded, "", nil), ""},
		"retired since":          {storedVCSRow(2024, "1000", dimensions.CarbonCreditRetired, ledgerRetirementDigest, &ledgerRetired), ""},
		"another vintage":        {storedVCSRow(2025, "1000", dimensions.CarbonCreditRecorded, "", nil), "vintage"},
		"another quantity":       {storedVCSRow(2024, "1001", dimensions.CarbonCreditRecorded, "", nil), "quantity"},
		"another issued instant": {issuedLaterRow(), "issued_at"},
	} {
		w := &carbonCreditStand{stored: tc.stored, recordTaken: true}
		store, tx := newCarbonCreditStore(t, w)
		stored, err := store.RecordCarbonCreditCertificate(context.Background(), ledgerOrg, recordedVCS(t))
		if tc.conflict != "" {
			var conflict *dimensions.CertificateConflictError
			require.ErrorAs(t, err, &conflict, name)
			require.Equal(t, tc.conflict, conflict.Field, name)
			require.True(t, tx.rolledBack, name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, dimensions.CarbonCreditStatus(tc.stored[7].(string)), stored.Status, name)
		require.Equal(t, "1000", stored.Quantity.String(), name)
		require.True(t, tx.committed, "a replay is a successful no-op", name)
		require.Empty(t, stepExecs(tx), "a replay moves no lifecycle", name)
		require.Equal(t, []any{ledgerOrg, "vcs", "VCS-001-2024"}, w.queries[0].args, name)
	}
}

// issuedLaterRow is the stored certificate under an issued instant one
// second later.
func issuedLaterRow() []any {
	row := storedVCSRow(2024, "1000", dimensions.CarbonCreditRecorded, "", nil)
	row[5] = ledgerIssued.Add(time.Second)
	return row
}

func TestStore_RecordCarbonCreditCertificate_RefusesBeforeTheTransaction(t *testing.T) {
	begun := 0
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		begun++
		return nil, errors.New("the transaction must not begin")
	}}, newTestLogger(), nil)

	retiring := recordedVCS(t)
	retiring.Status = dimensions.CarbonCreditRetired
	_, err := store.RecordCarbonCreditCertificate(context.Background(), ledgerOrg, retiring)
	require.ErrorContains(t, err, "a certificate is recorded in the recorded state")
	broken := recordedVCS(t)
	broken.Vintage = 0
	var invalid *dimensions.CertificateValidationError
	_, err = store.RecordCarbonCreditCertificate(context.Background(), ledgerOrg, broken)
	require.ErrorAs(t, err, &invalid)
	_, err = store.RecordCarbonCreditCertificate(context.Background(), "not-a-uuid", recordedVCS(t))
	require.Error(t, err, "an organization id that is not a UUID")
	require.Zero(t, begun)
}

func TestStore_RetireCarbonCreditCertificate_WritesTheGuardedStep(t *testing.T) {
	w := &carbonCreditStand{stored: storedVCSRow(2024, "1000", dimensions.CarbonCreditRecorded, "", nil)}
	store, tx := newCarbonCreditStore(t, w)

	retired, err := store.RetireCarbonCreditCertificate(context.Background(), "{"+ledgerOrg+"}", ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.NoError(t, err)
	require.True(t, tx.committed)
	require.Equal(t, dimensions.CarbonCreditRetired, retired.Status)
	require.Equal(t, ledgerRetirementDigest, retired.EvidenceDigest)
	require.Equal(t, &ledgerRetired, retired.RetiredAt)
	require.Equal(t, "1000", retired.Quantity.String(), "the recorded facts stay")

	requireGuardedStep(t, stepExecs(tx), dimensions.CarbonCreditRetired, ledgerRetirementDigest, ledgerRetired, dimensions.CarbonCreditRecorded)
	require.Equal(t, []any{ledgerOrg, "vcs", "VCS-001-2024"}, w.queries[0].args, "the stored record is read inside the organization first")
}

// TestStore_RetireCarbonCreditCertificate_ReplayConflictAndRefusal: the same
// retirement is the stored record and writes nothing; other evidence is a
// conflict; a certificate past its retirement is refused by its status.
func TestStore_RetireCarbonCreditCertificate_ReplayConflictAndRefusal(t *testing.T) {
	retiredRow := storedVCSRow(2024, "1000", dimensions.CarbonCreditRetired, ledgerRetirementDigest, &ledgerRetired)
	for name, tc := range map[string]struct {
		stored  []any
		digest  string
		at      time.Time
		refusal string
	}{
		"the same retirement again": {retiredRow, ledgerRetirementDigest, ledgerRetired, ""},
		"other evidence":            {retiredRow, ledgerOtherDigest, ledgerRetired, "retirement_evidence_digest"},
		"another instant":           {retiredRow, ledgerRetirementDigest, ledgerRetired.Add(time.Microsecond), "retired_at"},
		"already expired":           {storedVCSRow(2024, "1000", dimensions.CarbonCreditExpired, ledgerRetirementDigest, &ledgerRetired), ledgerRetirementDigest, ledgerRetired, "is \"expired\""},
	} {
		w := &carbonCreditStand{stored: tc.stored}
		store, tx := newCarbonCreditStore(t, w)
		stored, err := store.RetireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef, tc.digest, tc.at)
		if tc.refusal == "" {
			require.NoError(t, err, name)
			require.Equal(t, dimensions.CarbonCreditRetired, stored.Status, name)
			require.Equal(t, ledgerRetirementDigest, stored.EvidenceDigest, name)
			require.True(t, tx.committed, "a replay is a successful no-op", name)
			require.Empty(t, stepExecs(tx), name)
			continue
		}
		require.ErrorContains(t, err, tc.refusal, name)
		require.True(t, tx.rolledBack, name)
		require.Empty(t, stepExecs(tx), name)
	}
}

func TestStore_ExpireAndRevokeCertificates(t *testing.T) {
	retiredRow := storedVCSRow(2024, "1000", dimensions.CarbonCreditRetired, ledgerRetirementDigest, &ledgerRetired)
	for name, conclude := range map[string]func(*Store) (dimensions.CarbonCreditCertificate, error){
		"expire": func(s *Store) (dimensions.CarbonCreditCertificate, error) {
			return s.ExpireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef)
		},
		"revoke": func(s *Store) (dimensions.CarbonCreditCertificate, error) {
			return s.RevokeCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef)
		},
	} {
		want := dimensions.CarbonCreditExpired
		if name == "revoke" {
			want = dimensions.CarbonCreditRevoked
		}

		w := &carbonCreditStand{stored: retiredRow}
		store, tx := newCarbonCreditStore(t, w)
		done, err := conclude(store)
		require.NoError(t, err, name)
		require.Equal(t, want, done.Status, name)
		require.Equal(t, ledgerRetirementDigest, done.EvidenceDigest, "the retirement facts stay as recorded", name)
		require.Equal(t, &ledgerRetired, done.RetiredAt, name)
		requireGuardedStep(t, stepExecs(tx), want, ledgerRetirementDigest, ledgerRetired, dimensions.CarbonCreditRetired)

		// Concluding it again is the stored record; a certificate that was
		// never retired is refused by its status.
		again := &carbonCreditStand{stored: storedVCSRow(2024, "1000", want, ledgerRetirementDigest, &ledgerRetired)}
		store, tx = newCarbonCreditStore(t, again)
		replay, err := conclude(store)
		require.NoError(t, err, name)
		require.Equal(t, want, replay.Status, name)
		require.Empty(t, stepExecs(tx), name)

		early := &carbonCreditStand{stored: storedVCSRow(2024, "1000", dimensions.CarbonCreditRecorded, "", nil)}
		store, tx = newCarbonCreditStore(t, early)
		_, err = conclude(store)
		var transition *dimensions.CertificateTransitionError
		require.ErrorAs(t, err, &transition, name)
		require.Equal(t, dimensions.CarbonCreditRecorded, transition.From, name)
		require.True(t, tx.rolledBack, name)
	}
}

// TestStore_CarbonCredit_StepTouchingNoRowRollsBack: the guarded UPDATE that
// reaches no row means a concurrent step moved the certificate first; the
// whole transaction rolls back rather than report a state it did not write.
func TestStore_CarbonCredit_StepTouchingNoRowRollsBack(t *testing.T) {
	w := &carbonCreditStand{stored: storedVCSRow(2024, "1000", dimensions.CarbonCreditRecorded, "", nil), stepSkipped: true}
	store, tx := newCarbonCreditStore(t, w)

	_, err := store.RetireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.ErrorContains(t, err, "store certificate (vcs, VCS-001-2024) as retired: modified 0 rows")
	require.True(t, tx.rolledBack)
	require.False(t, tx.committed)
}

func TestStore_CarbonCredit_NotRecordedIsNamed(t *testing.T) {
	store, tx := newCarbonCreditStore(t, &carbonCreditStand{})
	_, err := store.RetireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.ErrorIs(t, err, dimensions.ErrCertificateNotFound)
	require.ErrorContains(t, err, `registry "vcs" serial "VCS-001-2024"`)
	_, err = store.ExpireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef)
	require.ErrorIs(t, err, dimensions.ErrCertificateNotFound)
	_, err = store.RevokeCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef)
	require.ErrorIs(t, err, dimensions.ErrCertificateNotFound)
	require.True(t, tx.rolledBack)
}

func TestStore_CarbonCredit_LifecycleRefusesBeforeTheTransaction(t *testing.T) {
	begun := 0
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		begun++
		return nil, errors.New("the transaction must not begin")
	}}, newTestLogger(), nil)
	ctx := context.Background()

	_, err := store.RetireCarbonCreditCertificate(ctx, ledgerOrg, ledgerRef, "NOT-A-DIGEST", ledgerRetired)
	require.ErrorContains(t, err, "retirement_evidence_digest must be the 64-character lowercase hex SHA-256")
	_, err = store.RetireCarbonCreditCertificate(ctx, ledgerOrg, ledgerRef, ledgerRetirementDigest, ledgerRetired.Add(time.Nanosecond))
	require.ErrorContains(t, err, "retired_at must not carry sub-microsecond precision")
	_, err = store.RetireCarbonCreditCertificate(ctx, "not-a-uuid", ledgerRef, ledgerRetirementDigest, ledgerRetired)
	require.Error(t, err, "an organization id that is not a UUID")
	_, err = store.ExpireCarbonCreditCertificate(ctx, ledgerOrg, dimensions.CertificateRef{RegistryID: "vcs"})
	require.ErrorContains(t, err, "serial is required")
	_, err = store.RevokeCarbonCreditCertificate(ctx, ledgerOrg, dimensions.CertificateRef{RegistryID: "vcs", Serial: " "})
	require.Error(t, err, "a padded serial could only ever be replayed by the same typo")
	require.Zero(t, begun)
}

// TestStore_CarbonCredit_EveryStatementIsScopedToTheOrganization: the
// container-backed tests read as a login that bypasses RLS, so the explicit
// predicates are the only scope there is. The recording names the
// organization first; the load and the guarded step carry the predicate.
func TestStore_CarbonCredit_EveryStatementIsScopedToTheOrganization(t *testing.T) {
	require.True(t, strings.HasPrefix(certificateInsertSQL, "INSERT INTO carbon_credit_certificates (org_id, registry_id, serial, vintage, quantity_text, retirement_evidence_digest, issued_at, retired_at, status) VALUES ($1,"))
	require.True(t, strings.HasSuffix(certificateLoadSQL, "FROM carbon_credit_certificates WHERE org_id = $1 AND registry_id = $2 AND serial = $3"), certificateLoadSQL)
	require.True(t, strings.HasSuffix(certificateTransitionSQL, "WHERE org_id = $1 AND registry_id = $2 AND serial = $3 AND status = $7"), certificateTransitionSQL)
}

// TestStore_CarbonCredit_NeverTouchesAnotherLedger: recording a certificate
// and moving its lifecycle issue statements against the certificate table
// only — never the unit ledger, the recorded results, the money log or a
// wallet, so no gross emission total or balance can change.
func TestStore_CarbonCredit_NeverTouchesAnotherLedger(t *testing.T) {
	retiredRow := storedVCSRow(2024, "1000", dimensions.CarbonCreditRetired, ledgerRetirementDigest, &ledgerRetired)
	for name, act := range map[string]func(*Store) error{
		"record": func(s *Store) error {
			_, err := s.RecordCarbonCreditCertificate(context.Background(), ledgerOrg, recordedVCS(t))
			return err
		},
		"retire": func(s *Store) error {
			_, err := s.RetireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef, ledgerRetirementDigest, ledgerRetired)
			return err
		},
		"expire": func(s *Store) error {
			_, err := s.ExpireCarbonCreditCertificate(context.Background(), ledgerOrg, ledgerRef)
			return err
		},
	} {
		w := &carbonCreditStand{stored: retiredRow}
		store, tx := newCarbonCreditStore(t, w)
		require.NoError(t, act(store), name)
		for _, stmt := range append(w.queries, execCalls(tx)...) {
			if stmt.sql == dimensionaIsolationExec {
				continue
			}
			require.Contains(t, stmt.sql, "carbon_credit_certificates", name)
			for _, foreign := range []string{"eco_units", "dimensional_components", "dimensional_methods", "request_logs", "org_credits"} {
				require.NotContains(t, stmt.sql, foreign, "%s: %s", name, foreign)
			}
		}
	}
}

// TestCarbonCreditStand_RefusesWhatItIsMeantToPin: known-red controls for
// the double. A recording under another organization, a step without its
// status guard and a load that drops an identity column each fail on the
// statement text, so no store path can pass them unnoticed.
func TestCarbonCreditStand_RefusesWhatItIsMeantToPin(t *testing.T) {
	w := &carbonCreditStand{}
	_, err := w.exec(context.Background(), certificateInsertSQL, "another-org", "vcs", "VCS-001-2024", int32(2024), "1000", nil, ledgerIssued, nil, dimensions.CarbonCreditRecorded)
	require.ErrorContains(t, err, "does not scope the organization first")
	_, err = w.exec(context.Background(), strings.TrimSuffix(certificateTransitionSQL, " AND status = $7"), ledgerOrg, "vcs", "VCS-001-2024", dimensions.CarbonCreditRetired, ledgerRetirementDigest, ledgerRetired, dimensions.CarbonCreditRecorded)
	require.ErrorContains(t, err, "statement with 6 bind parameters got 7 arguments")
	unguarded := strings.Replace(certificateTransitionSQL, " AND status = $7", "", 1) + " AND status = $6"
	_, err = w.exec(context.Background(), unguarded, ledgerOrg, "vcs", "VCS-001-2024", dimensions.CarbonCreditRetired, ledgerRetirementDigest, ledgerRetired)
	require.ErrorContains(t, err, "not guarded by the status it was read in")
	_, err = w.exec(context.Background(), `UPDATE carbon_credit_certificates SET status = $4, retirement_evidence_digest = $5, retired_at = $6 WHERE org_id = $1`, ledgerOrg, "vcs", "VCS-001-2024", dimensions.CarbonCreditRetired, ledgerRetirementDigest, ledgerRetired, dimensions.CarbonCreditRecorded)
	require.ErrorContains(t, err, "statement with 6 bind parameters got 7 arguments")
	err = w.queryRow(context.Background(), strings.Replace(certificateLoadSQL, "AND serial = $3", "", 1), ledgerOrg, "vcs", "VCS-001-2024").Scan()
	require.ErrorContains(t, err, "statement with 2 bind parameters got 3 arguments")
	require.ErrorIs(t, w.queryRow(context.Background(), certificateLoadSQL, ledgerOrg, "vcs", "VCS-001-2024").Scan(), pgx.ErrNoRows, "the full identity reaches the stand's own answer")
}
