package cli

import (
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

const (
	riGapDBID     = "29c9d774-56c5-4f90-ae05-4a4d8f9810d8"
	riGapDBOrg    = "02ad9b3c-d676-44e4-82ba-f3bb11fd2e1d"
	riGapDBUpdate = "UPDATE request_admissions"
	riGapDBLookup = "SELECT a.state, EXISTS"
	riGapDBLock   = "SELECT state FROM request_admissions"
	riGapDBInsert = "INSERT INTO request_terminal_facts"
	riGapDBVerify = "SELECT org_id ="
)

func fuzzRiGapDB(f *fuzzSeedRegistrar) {
	riGapDispatch(f, riGapDBAdmitError, riGapDBVoidError, riGapDBVoidWon, riGapDBVoidAbsent,
		riGapDBVoidReadError, riGapDBVoidFacts, riGapDBVoidIdempotent, riGapDBVoidResolved,
		riGapDBBeginError, riGapDBLockAbsent, riGapDBLockError, riGapDBLockVoided,
		riGapDBInsertError, riGapDBInsertConflict, riGapDBCommitIdentical, riGapDBCommitDiverged,
		riGapDBCommitAbsent, riGapDBCommitUnreadable)
}

func riGapDBRecord(text string) terminalFactsRecord {
	return terminalFactsRecord{InvocationID: riGapDBID, OrgID: riGapDBOrg, Kind: invocationKindChat,
		ClientRequestID: text, Fields: map[string]string{"event_type": "request.completed", "tokens_in": "7"}}
}

func riGapDBRequirePGError(t *testing.T, err error, message string) {
	t.Helper()
	var p *pgconn.PgError
	require.ErrorAs(t, err, &p)
	require.Equal(t, "40003", p.Code)
	require.Equal(t, message, p.Message)
}

func riGapDBAdmitError(t *testing.T, text string) {
	t.Helper()
	step := riGapPGError("INSERT INTO request_admissions", 'I', text)
	step.contains = []string{riGapDBID, riGapDBOrg, text, "'admitted'"}
	s := NewPGInvocationStore(riGapPGPool(t, []riGapPGExchange{step}))
	err := s.AdmitInvocation(t.Context(), admissionRecord{InvocationID: riGapDBID, OrgID: riGapDBOrg, Kind: invocationKindChat, ClientRequestID: text})
	riGapDBRequirePGError(t, err, text)
}

func riGapDBVoidError(t *testing.T, text string) {
	t.Helper()
	step := riGapPGError(riGapDBUpdate, 'I', text)
	step.contains = []string{riGapDBID, "state = 'admitted'", "NOT EXISTS"}
	s := NewPGInvocationStore(riGapPGPool(t, []riGapPGExchange{step}))
	riGapDBRequirePGError(t, s.VoidInvocation(t.Context(), riGapDBID), text)
}

func riGapDBVoidWon(t *testing.T, _ string) {
	t.Helper()
	step := riGapPGCommand(riGapDBUpdate, "UPDATE 1", 'I', riGapDBID, "SET state = 'voided'", "NOT EXISTS")
	s := NewPGInvocationStore(riGapPGPool(t, []riGapPGExchange{step}))
	require.NoError(t, s.VoidInvocation(t.Context(), riGapDBID))
}

func riGapDBReadVoid(t *testing.T, read riGapPGExchange) error {
	t.Helper()
	steps := []riGapPGExchange{riGapPGCommand(riGapDBUpdate, "UPDATE 0", 'I', riGapDBID, "state = 'admitted'", "NOT EXISTS"), read}
	return NewPGInvocationStore(riGapPGPool(t, steps)).VoidInvocation(t.Context(), riGapDBID)
}

func riGapDBVoidRow(values ...string) riGapPGExchange {
	return riGapPGRows(riGapDBLookup, 'I', []uint32{pgtype.TextOID, pgtype.BoolOID}, values, riGapDBID, "FROM request_terminal_facts")
}

func riGapDBVoidAbsent(t *testing.T, _ string) {
	t.Helper()
	err := riGapDBReadVoid(t, riGapDBVoidRow())
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.ErrorContains(t, err, "void target "+riGapDBID+" missing")
}

func riGapDBVoidReadError(t *testing.T, text string) {
	t.Helper()
	err := riGapDBReadVoid(t, riGapPGError(riGapDBLookup, 'I', text))
	riGapDBRequirePGError(t, err, text)
}

func riGapDBVoidFacts(t *testing.T, _ string) {
	t.Helper()
	err := riGapDBReadVoid(t, riGapDBVoidRow("admitted", "t"))
	require.ErrorIs(t, err, ErrInvocationTerminal)
	require.ErrorContains(t, err, "lost the race to terminal facts")
}

func riGapDBVoidIdempotent(t *testing.T, _ string) {
	t.Helper()
	require.NoError(t, riGapDBReadVoid(t, riGapDBVoidRow("voided", "f")))
}

func riGapDBVoidResolved(t *testing.T, _ string) {
	t.Helper()
	err := riGapDBReadVoid(t, riGapDBVoidRow("reconciled", "f"))
	require.ErrorIs(t, err, ErrInvocationTerminal)
	require.ErrorContains(t, err, `lost the race to state "reconciled"`)
}

func riGapDBBeginError(t *testing.T, text string) {
	t.Helper()
	s := NewPGInvocationStore(riGapPGPool(t, []riGapPGExchange{riGapPGError("begin", 'I', text)}))
	err := s.RecordTerminalFacts(t.Context(), riGapDBRecord(text))
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	riGapDBRequirePGError(t, err, text)
}

func riGapDBLockRow(values ...string) riGapPGExchange {
	return riGapPGRows(riGapDBLock, 'T', []uint32{pgtype.TextOID}, values, riGapDBID, riGapDBOrg, "FOR UPDATE")
}

func riGapDBWrite(t *testing.T, text string, steps ...riGapPGExchange) error {
	t.Helper()
	steps = append([]riGapPGExchange{riGapPGCommand("begin", "BEGIN", 'T')}, steps...)
	s := NewPGInvocationStore(riGapPGPool(t, steps))
	return s.RecordTerminalFacts(t.Context(), riGapDBRecord(text))
}

func riGapDBRollback() riGapPGExchange { return riGapPGCommand("rollback", "ROLLBACK", 'I') }

func riGapDBLockAbsent(t *testing.T, text string) {
	t.Helper()
	err := riGapDBWrite(t, text, riGapDBLockRow(), riGapDBRollback())
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.ErrorContains(t, err, "missing for terminal facts")
}

func riGapDBLockError(t *testing.T, text string) {
	t.Helper()
	err := riGapDBWrite(t, text, riGapPGError(riGapDBLock, 'E', text), riGapDBRollback())
	riGapDBRequirePGError(t, err, text)
}

func riGapDBLockVoided(t *testing.T, text string) {
	t.Helper()
	err := riGapDBWrite(t, text, riGapDBLockRow("voided"), riGapDBRollback())
	require.ErrorIs(t, err, ErrInvocationVoided)
	require.ErrorContains(t, err, riGapDBID)
}

func riGapDBInsertError(t *testing.T, text string) {
	t.Helper()
	err := riGapDBWrite(t, text, riGapDBLockRow("admitted"), riGapPGError(riGapDBInsert, 'E', text), riGapDBRollback())
	riGapDBRequirePGError(t, err, text)
}

func riGapDBInsertStep(tag, text string) riGapPGExchange {
	return riGapPGCommand(riGapDBInsert, tag, 'T', riGapDBID, riGapDBOrg, text, "ON CONFLICT (invocation_id)", "event = EXCLUDED.event")
}

func riGapDBInsertConflict(t *testing.T, text string) {
	t.Helper()
	err := riGapDBWrite(t, text, riGapDBLockRow("admitted"), riGapDBInsertStep("INSERT 0 0", text), riGapDBRollback())
	require.ErrorIs(t, err, ErrTerminalFactsDivergent)
	require.ErrorContains(t, err, riGapDBID)
}

func riGapDBCommit(t *testing.T, text string, read riGapPGExchange) error {
	t.Helper()
	read.contains = []string{riGapDBID, riGapDBOrg, text, "FROM request_terminal_facts WHERE invocation_id ="}
	return riGapDBWrite(t, text, riGapDBLockRow("admitted"), riGapDBInsertStep("INSERT 0 1", text), riGapPGError("commit", 'I', "commit outcome unknown"), read)
}

func riGapDBVerifyRow(values ...string) riGapPGExchange {
	return riGapPGRows(riGapDBVerify, 'I', []uint32{pgtype.BoolOID}, values)
}

func riGapDBCommitIdentical(t *testing.T, text string) {
	t.Helper()
	require.NoError(t, riGapDBCommit(t, text, riGapDBVerifyRow("t")))
}

func riGapDBCommitDiverged(t *testing.T, text string) {
	t.Helper()
	err := riGapDBCommit(t, text, riGapDBVerifyRow("f"))
	require.ErrorIs(t, err, ErrTerminalFactsDivergent)
	require.ErrorContains(t, err, riGapDBID)
}

func riGapDBCommitAbsent(t *testing.T, text string) {
	t.Helper()
	err := riGapDBCommit(t, text, riGapDBVerifyRow())
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	riGapDBRequirePGError(t, err, "commit outcome unknown")
}

func riGapDBCommitUnreadable(t *testing.T, text string) {
	t.Helper()
	err := riGapDBCommit(t, text, riGapPGError(riGapDBVerify, 'I', text))
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.ErrorContains(t, err, "commit outcome unknown")
	require.ErrorContains(t, err, "verify terminal facts "+riGapDBID)
	require.ErrorContains(t, err, text)
}
