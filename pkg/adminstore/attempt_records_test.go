package adminstore

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/attemptmeta"
	"github.com/stretchr/testify/require"
)

func answeredAttempt(n int) AttemptRecord {
	start, end := int64(2), int64(7)
	return AttemptRecord{Ordinal: n, Hop: 1, Pass: n, CandidateID: "target-a", Provider: "openai", ModelRequested: "gpt-4", Outcome: "executed", Termination: "completed", StartMS: &start, EndMS: &end}
}

func TestAttemptCaptureShape(t *testing.T) {
	a, b := answeredAttempt(1), answeredAttempt(3)
	zero := int64(0)
	a.FirstByteMS = &zero
	skew := int64(8)
	b.FirstByteMS = &skew
	c := AttemptCapture{Dispatched: 3, LifecycleComplete: true, Records: []AttemptRecord{b, a}}
	rows, coverage, err := c.Shape()
	require.NoError(t, err)
	require.Equal(t, "partial", coverage)
	require.Equal(t, 1, rows[0].Ordinal)
	require.Nil(t, rows[0].FirstByteMS)
	require.EqualValues(t, 7, *rows[0].EndMS)
	require.Equal(t, 3, rows[1].Ordinal)
	require.Nil(t, rows[1].StartMS)
	require.Nil(t, rows[1].EndMS)
	require.Nil(t, rows[1].FirstByteMS)
}

func TestAttemptCaptureBounds(t *testing.T) {
	rows := make([]AttemptRecord, 256)
	for i := range rows {
		rows[i] = answeredAttempt(i + 1)
	}
	for _, tc := range []struct {
		n    int
		want string
	}{{256, "complete"}, {257, "partial"}} {
		got, coverage, err := (AttemptCapture{Dispatched: tc.n, LifecycleComplete: true, Records: rows}).Shape()
		require.NoError(t, err)
		require.Len(t, got, 256)
		require.Equal(t, tc.want, coverage)
	}
	_, _, err := (AttemptCapture{Dispatched: 257, LifecycleComplete: true, Records: append(rows, answeredAttempt(257))}).Shape()
	require.Error(t, err)
}

func TestAttemptCaptureBuilderRetainsFirstOrdinals(t *testing.T) {
	var builder attemptmeta.CaptureBuilder
	for n := 257; n >= 1; n-- {
		builder.Observe(answeredAttempt(n))
	}
	c := builder.Snapshot()
	require.Equal(t, 257, c.Dispatched)
	require.Len(t, c.Records, 256)
	for i, row := range c.Records {
		require.Equal(t, i+1, row.Ordinal)
	}
	rows, coverage, err := c.Shape()
	require.NoError(t, err)
	require.Equal(t, c.Records, rows)
	require.Equal(t, "partial", coverage)
}

func TestAttemptCaptureRejectsInvalidMetadata(t *testing.T) {
	for _, change := range []func(*AttemptRecord){
		func(r *AttemptRecord) { r.Ordinal = 0 },
		func(r *AttemptRecord) { r.Provider = "https://private.example" },
		func(r *AttemptRecord) { r.ErrorClass = "raw upstream message" },
		func(r *AttemptRecord) { r.NoSend = true },
	} {
		row := answeredAttempt(1)
		change(&row)
		_, _, err := (AttemptCapture{Dispatched: 1, LifecycleComplete: true, Records: []AttemptRecord{row}}).Shape()
		require.Error(t, err)
	}
	_, _, err := (AttemptCapture{Dispatched: 2, LifecycleComplete: true, Records: []AttemptRecord{answeredAttempt(1), answeredAttempt(1)}}).Shape()
	require.Error(t, err)
}
