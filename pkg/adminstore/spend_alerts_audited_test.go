package adminstore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type spendAlertTestRow struct {
	threshold *float64
	webhook   *string
	err       error
}

func TestSpendAlertReasonDoesNotPersistWebhook(t *testing.T) {
	url := "https://fixture.invalid/original"
	tx := &spendAlertTxFixture{before: spendAlertTestRow{webhook: &url}, after: spendAlertTestRow{}}
	db := &mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }}
	store := newForTest(db, newTestLogger(), nil)
	rec := AuditLogEntryRecord{ID: "event-2", Action: "update", Resource: "org_spend_alert_settings", Reason: "remove " + url}
	require.NoError(t, store.UpdateOrgSpendAlertSettingsAudited(context.Background(), "org-1", nil, nil, rec))
	require.Equal(t, "[REDACTED]", tx.insertArgs[12])
}

func TestSpendAlertReasonRedactsBeforeCap(t *testing.T) {
	old, replacement := "sample-route", "sample-route-longer"
	tests := []struct{ name, reason, want string }{
		{"ordinary", "  planned maintenance  ", "planned maintenance"},
		{"overlapping", "replace sample-route-longer", "[REDACTED]"},
		{"crosses cap", strings.Repeat("a", 509) + replacement, "[REDACTED]"},
		{"after cap", strings.Repeat("a", 520) + old, "[REDACTED]"},
		{"unicode cap", strings.Repeat("界", 513), strings.Repeat("界", 512)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, spendAlertAuditReason(tc.reason, &old, &replacement))
		})
	}
	trimmedWebhook := "  sample-route \t"
	require.Equal(t, "[REDACTED]", spendAlertAuditReason("notification to sample-route", &trimmedWebhook, nil))
}

func (r spendAlertTestRow) Scan(dst ...any) error {
	if r.err != nil {
		return r.err
	}
	*dst[0].(**float64) = r.threshold
	*dst[1].(**string) = r.webhook
	return nil
}

type spendAlertTxFixture struct {
	before, after         spendAlertTestRow
	failInsert            bool
	commitErr             error
	committed, rolledBack bool
	insertArgs            []any
	inserts               int
}

func (f *spendAlertTxFixture) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	if strings.Contains(query, "FOR UPDATE") {
		return f.before
	}
	if strings.Contains(query, "UPDATE organizations") {
		return f.after
	}
	return &mockPGXRow{err: sql.ErrNoRows}
}

func (f *spendAlertTxFixture) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected query")
}

func (f *spendAlertTxFixture) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(query, "INSERT INTO admin_audit_logs") {
		f.inserts++
		f.insertArgs = args
		if f.failInsert {
			return pgconn.CommandTag{}, errors.New("journal refused")
		}
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (f *spendAlertTxFixture) Commit(context.Context) error   { f.committed = true; return f.commitErr }
func (f *spendAlertTxFixture) Rollback(context.Context) error { f.rolledBack = true; return nil }

func TestSpendAlertAuditedTransaction(t *testing.T) {
	oldThreshold, newThreshold := 7.77, 1.01
	oldURL, newURL := "https://fixture.invalid/original", "https://fixture.invalid/updated"
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit", true: "journal failure"}[fail], func(t *testing.T) {
			tx := &spendAlertTxFixture{before: spendAlertTestRow{threshold: &oldThreshold, webhook: &oldURL}, after: spendAlertTestRow{threshold: &newThreshold, webhook: &newURL}, failInsert: fail}
			db := &mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }}
			store := newForTest(db, newTestLogger(), nil)
			rec := AuditLogEntryRecord{ID: "event-1", Action: "update", Resource: "org_spend_alert_settings", AdminID: "actor", Reason: "maintenance"}
			err := store.UpdateOrgSpendAlertSettingsAudited(context.Background(), "org-1", &newThreshold, &newURL, rec)
			if fail {
				require.Error(t, err)
				require.False(t, tx.committed)
			} else {
				require.NoError(t, err)
				require.True(t, tx.committed)
			}
			require.True(t, tx.rolledBack)
			require.Equal(t, 1, tx.inserts)
			require.Len(t, tx.insertArgs, 14)
			require.JSONEq(t, `{"threshold_usd":7.77,"webhook_set":true}`, tx.insertArgs[10].(string))
			require.JSONEq(t, `{"threshold_usd":1.01,"webhook_set":true}`, tx.insertArgs[11].(string))
			require.Contains(t, tx.insertArgs[3], "webhook_changed=true")
			require.Equal(t, "maintenance", tx.insertArgs[12])
		})
	}
}

func TestSpendAlertAuditWebhookPresenceAndChange(t *testing.T) {
	one, same, other, empty := "https://fixture.invalid/one", "https://fixture.invalid/one", "https://fixture.invalid/other", ""
	tests := []struct {
		name                string
		before, after       *string
		beforeSet, afterSet string
		details             string
	}{
		{"unset unchanged", nil, nil, `false`, `false`, "org=org-1 webhook_changed=false"},
		{"same value", &one, &same, `true`, `true`, "org=org-1 webhook_changed=false"},
		{"replacement", &one, &other, `true`, `true`, "org=org-1 webhook_changed=true"},
		{"setup", nil, &one, `false`, `true`, "org=org-1 webhook_changed=true"},
		{"clear", &one, nil, `true`, `false`, "org=org-1 webhook_changed=true"},
		{"empty string is set", nil, &empty, `false`, `true`, "org=org-1 webhook_changed=true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := &spendAlertTxFixture{before: spendAlertTestRow{webhook: tc.before}, after: spendAlertTestRow{webhook: tc.after}}
			store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }}, newTestLogger(), nil)
			rec := AuditLogEntryRecord{ID: "event", Action: "update", Resource: "org_spend_alert_settings", Details: "org=org-1", Reason: "maintenance"}
			require.NoError(t, store.UpdateOrgSpendAlertSettingsAudited(context.Background(), "org-1", nil, tc.after, rec))
			require.Equal(t, tc.details, tx.insertArgs[3])
			require.JSONEq(t, `{"threshold_usd":null,"webhook_set":`+tc.beforeSet+`}`, tx.insertArgs[10].(string))
			require.JSONEq(t, `{"threshold_usd":null,"webhook_set":`+tc.afterSet+`}`, tx.insertArgs[11].(string))
			for _, index := range []int{3, 10, 11, 12} {
				value := tx.insertArgs[index].(string)
				require.NotContains(t, value, "fixture.invalid")
				require.NotContains(t, value, "sha256:")
				require.NotContains(t, value, "fingerprint")
			}
		})
	}
}

func TestSpendAlertAuditedMissingAndCommitFailure(t *testing.T) {
	t.Run("missing organization", func(t *testing.T) {
		tx := &spendAlertTxFixture{before: spendAlertTestRow{err: pgx.ErrNoRows}}
		store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }}, newTestLogger(), nil)
		err := store.UpdateOrgSpendAlertSettingsAudited(context.Background(), "missing", nil, nil, AuditLogEntryRecord{})
		require.ErrorIs(t, err, ErrNotFound)
		require.True(t, tx.rolledBack)
		require.False(t, tx.committed)
		require.Zero(t, tx.inserts)
	})
	t.Run("commit failure", func(t *testing.T) {
		failure := errors.New("commit failed")
		tx := &spendAlertTxFixture{commitErr: failure}
		store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }}, newTestLogger(), nil)
		err := store.UpdateOrgSpendAlertSettingsAudited(context.Background(), "org-1", nil, nil, AuditLogEntryRecord{ID: "event"})
		require.ErrorIs(t, err, failure)
		require.Equal(t, 1, tx.inserts)
		require.True(t, tx.rolledBack)
	})
}
