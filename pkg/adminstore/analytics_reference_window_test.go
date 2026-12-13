package adminstore

import (
	"net/url"
	"testing"
	"time"
)

func TestReferenceRawWindowGrid(t *testing.T) {
	noon := time.Date(2024, 3, 3, 12, 0, 0, 0, time.UTC)
	q := &AnalyticsQuery{OrgID: "org", From: noon.Add(-time.Second), To: noon.Add(8 * time.Nanosecond), Metrics: []string{"requests"}, Granularity: "none", TZ: time.UTC}
	built, err := buildAnalyticsSQL(q)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]any{built.MainArgs, built.TotalsArgs} {
		if got := args[2].(time.Time); !got.Equal(noon.Add(time.Microsecond)) {
			t.Fatalf("end = %s", got)
		}
		if !noon.Before(args[2].(time.Time)) {
			t.Fatal("noon must belong to window")
		}
	}
	q.From, q.To = noon.Add(8*time.Nanosecond), noon.Add(time.Second)
	built, err = buildAnalyticsSQL(q)
	if err != nil {
		t.Fatal(err)
	}
	if got := built.TotalsArgs[1].(time.Time); !got.Equal(noon.Add(time.Microsecond)) || !noon.Before(got) {
		t.Fatalf("start = %s", got)
	}
}

func TestReferencePreviousBoundsBeforeGrid(t *testing.T) {
	base := time.Date(2024, 3, 3, 12, 0, 0, 0, time.UTC)
	from, to := base.Add(900*time.Nanosecond), base.Add(1200*time.Nanosecond)
	prev := from.Add(-to.Sub(from))
	args := analyticsPreviousArgs([]any{"org", time.Time{}, time.Time{}}, prev, from)
	if got := args[1].(time.Time); !got.Equal(base.Add(time.Microsecond)) {
		t.Fatalf("previous start = %s", got)
	}
	if got := args[2].(time.Time); !got.Equal(base.Add(time.Microsecond)) {
		t.Fatalf("previous end = %s", got)
	}
}

func TestReferenceFractionPrecisionRefusal(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		ok       bool
	}{
		{"2024-03-03T12:00:00Z", "2024-03-03T12:00:00.0000000008Z", false},
		{"2024-03-03T12:00:00.0000000008Z", "2024-03-03T12:00:01Z", false},
		{"2024-03-03T12:00:00.0000000000Z", "2024-03-03T12:00:01Z", true},
	} {
		v := url.Values{"org_id": {"org"}, "from": {tc.from}, "to": {tc.to}, "metrics": {"requests"}}
		_, err := ParseAnalyticsQuery(v, "UTC", time.Now())
		if (err == nil) != tc.ok {
			t.Errorf("%s..%s: %v", tc.from, tc.to, err)
		}
	}
}
