package adminstore

// Admission rules that refuse a meter registration or an observation
// delivery before the transaction opens: the description's text carrier,
// the organization identity behind the registry lock, and the JSON form
// of the observation instants.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// storeRecordingBegin answers every statement with the plain tx double and
// raises began once the store opens the transaction.
func storeRecordingBegin(began *bool) *Store {
	return newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		*began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)
}

func TestDimensionalMeter_DescriptionFollowsTheTextCarrier(t *testing.T) {
	m := dimensionalEnergyMeter()
	m.Description = "a\x00b"

	err := m.Validate()

	require.ErrorContains(t, err, "description must not contain a NUL character")
}

func TestDimensionalMeter_DescriptionLimitIsCountedInBytes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		description string
		accepted    bool
	}{
		{"1024 bytes in two-byte characters", strings.Repeat("é", 512), true},
		{"1025 bytes in 513 characters", strings.Repeat("é", 513), false},
		{"1025 bytes in ASCII", strings.Repeat("a", 1025), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := dimensionalEnergyMeter()
			m.Description = tc.description

			err := m.Validate()

			if tc.accepted {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "description must be valid UTF-8 of at most 1024 bytes")
		})
	}
}

func TestRegisterDimensionalMeter_SpellingsOfOneOrgShareTheLockAndTheScope(t *testing.T) {
	var calls []sqlCall
	tx := recordingMeterTx(&calls, &meterLatestRow{err: pgx.ErrNoRows})
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)
	const org = "6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11"
	alias := strings.ToUpper(org)

	for _, spelling := range []string{org, alias, "{" + alias + "}"} {
		_, created, err := store.RegisterDimensionalMeter(context.Background(), spelling, dimensionalEnergyMeter())
		require.NoError(t, err)
		require.True(t, created)
	}

	var locks [][]any
	for _, c := range calls {
		if strings.Contains(c.sql, "pg_advisory_xact_lock") {
			locks = append(locks, c.args)
		}
	}
	require.Len(t, locks, 3)
	require.Equal(t, []any{org, "energy.grid"}, locks[0], "the lock is keyed by the canonical org id and the meter")
	for _, lock := range locks[1:] {
		require.Equal(t, locks[0], lock, "spellings of one organization must hash to one lock, or two first registrations race at the version primary key")
	}
	for _, e := range tx.execs {
		require.Equal(t, org, e.args[0], "every statement must bind the canonical org id: %s", e.sql)
	}
}

func TestRegisterDimensionalMeter_RefusesAnOrgThatIsNotAUUID(t *testing.T) {
	// A 38-byte wrapper whose outer bytes are not braces: the UUID parser
	// would accept each of them as the UUID inside.
	const org = "6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11"
	for _, orgID := range []string{"org-a", "X" + org + "X", "[" + org + "]", "{" + org + "X", "X" + org + "}"} {
		var began bool
		store := storeRecordingBegin(&began)

		_, _, err := store.RegisterDimensionalMeter(context.Background(), orgID, dimensionalEnergyMeter())

		require.ErrorContains(t, err, "org_id must be a UUID", "org_id %q", orgID)
		require.False(t, began, "an organization id that cannot exist never opens a transaction: %q", orgID)
	}
}

func TestCanonicalOrgID_AcceptedSpellingsAreOneIdentity(t *testing.T) {
	const org = "6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11"
	for _, spelling := range []string{org, strings.ToUpper(org), "{" + org + "}", "urn:uuid:" + strings.ToUpper(org), "6BAA7F5B3E7E4D2B8E1A0C9F2A4D7E11"} {
		id, err := CanonicalOrgID(spelling)

		require.NoError(t, err, "%q", spelling)
		require.Equal(t, org, id, "%q", spelling)
	}
}

// jsonYearEdges pin distinct event/effective seconds at both JSON year edges.
var jsonYearEdges = []struct {
	eventDelivered     string
	eventWire          string
	effectiveDelivered string
	effectiveWire      string
}{
	{"0000-01-01T01:00:00.123456789+01:00", "0000-01-01T00:00:00.123456789Z",
		"0000-01-01T01:00:01.987654321+01:00", "0000-01-01T00:00:01.987654321Z"},
	{"9999-12-31T18:59:59.123456789-05:00", "9999-12-31T23:59:59.123456789Z",
		"9999-12-31T18:59:58.987654321-05:00", "9999-12-31T23:59:58.987654321Z"},
}

var jsonYearEdgeExpectedArgs = []struct {
	eventSeconds     string
	eventNanos       int32
	effectiveSeconds string
	effectiveNanos   int32
}{
	{"-62167219200", 123456789, "-62167219199", 987654321},
	{"253402300799", 123456789, "253402300798", 987654321},
}

// outsideJSONYears lie one second beyond either edge of the same range.
var outsideJSONYears = []string{"0000-01-01T00:59:59+01:00", "9999-12-31T19:00:00-05:00"}

func TestIngestDimensionalObservations_RefusesAnInstantWithoutAJSONForm(t *testing.T) {
	for _, instant := range outsideJSONYears {
		for _, field := range []string{"event_time", "effective_time"} {
			t.Run(instant+" "+field, func(t *testing.T) {
				var began bool
				outside, err := time.Parse(time.RFC3339Nano, instant)
				require.NoError(t, err)
				batch := dimensionalFrozenComponents(t)[:1]
				batch[0].EventTime, batch[0].EffectiveTime = dimensionalFrozenInstant, dimensionalFrozenInstant
				if field == "event_time" {
					batch[0].EventTime = outside
				} else {
					batch[0].EffectiveTime = outside
				}

				_, err = storeRecordingBegin(&began).IngestDimensionalObservations(context.Background(), dimensionalTestOrg, batch)

				var invalid *dimensions.ValidationError
				require.ErrorAs(t, err, &invalid)
				require.Contains(t, err.Error(), field+" must fall in the years 0000 to 9999 of the UTC calendar")
				require.False(t, began, "an instant that could never be read back never opens a transaction")
			})
		}
	}
}

func TestIngestDimensionalObservations_YearEdgeInstantsRoundTripToJSON(t *testing.T) {
	for i, edge := range jsonYearEdges {
		t.Run(edge.eventDelivered, func(t *testing.T) {
			eventAt, err := time.Parse(time.RFC3339Nano, edge.eventDelivered)
			require.NoError(t, err)
			batch := dimensionalFrozenComponents(t)[:1]
			batch[0].EventTime = eventAt
			batch[0].EffectiveTime, err = time.Parse(time.RFC3339Nano, edge.effectiveDelivered)
			require.NoError(t, err)
			var lookups []string
			tx := &policyTxDouble{execFn: dimensionalFreshInsert, queryRowFn: meterUnits(t, &lookups)}
			store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
				newTestLogger(), nil)

			result, err := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, batch)

			require.NoError(t, err)
			require.Equal(t, DimensionalIngestResult{Received: 1, Stored: 1}, result)
			var insert *policyExecRecord
			for j := range tx.execs {
				if strings.Contains(tx.execs[j].sql, "INSERT INTO dimensional_components") {
					insert = &tx.execs[j]
					break
				}
			}
			require.NotNil(t, insert, "ingest must issue its dimensional INSERT")
			require.GreaterOrEqual(t, len(insert.args), 20, "INSERT arguments must include both instant carriers")
			expected := jsonYearEdgeExpectedArgs[i]
			require.Equal(t, expected.eventSeconds, insert.args[16], "actual event_time seconds bound to INSERT")
			require.Equal(t, expected.eventNanos, insert.args[17], "actual event_time nanoseconds bound to INSERT")
			require.Equal(t, expected.effectiveSeconds, insert.args[18], "actual effective_time seconds bound to INSERT")
			require.Equal(t, expected.effectiveNanos, insert.args[19], "actual effective_time nanoseconds bound to INSERT")
			eventSec, eventNanos := insert.args[16].(string), insert.args[17].(int32)
			eventReadBack, err := dimensionalInstantFromCarrier(eventSec, eventNanos)
			require.NoError(t, err)
			effectiveSec, effectiveNanos := insert.args[18].(string), insert.args[19].(int32)
			effectiveReadBack, err := dimensionalInstantFromCarrier(effectiveSec, effectiveNanos)
			require.NoError(t, err)
			batch[0].EventTime, batch[0].EffectiveTime = eventReadBack, effectiveReadBack
			wire, err := json.Marshal(batch[0])
			require.NoError(t, err)
			require.Contains(t, string(wire), `"event_time":"`+edge.eventWire+`"`)
			require.Contains(t, string(wire), `"effective_time":"`+edge.effectiveWire+`"`)
		})
	}
}
