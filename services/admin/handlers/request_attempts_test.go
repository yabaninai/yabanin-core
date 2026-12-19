package handlers

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAttemptPageParameters(t *testing.T) {
	for _, tc := range []struct {
		query string
		limit int
	}{{"row_key=2", 25}, {"row_key=2&limit=1", 1}, {"row_key=2&limit=100", 100}} {
		key, limit, _, err := attemptPageParams(httptest.NewRequestWithContext(t.Context(), "GET", "/?"+tc.query, nil))
		require.NoError(t, err)
		require.EqualValues(t, 2, key)
		require.Equal(t, tc.limit, limit)
	}
	for _, q := range []string{"", "row_key=0", "row_key=1&limit=", "row_key=1&limit=0", "row_key=1&limit=101", "row_key=1&limit=1.5", "row_key=1&cursor=", "row_key=1&row_key=2", "row_key=1&payload_grant=token", "row_key=1&cursor=%zz"} {
		_, _, _, err := attemptPageParams(httptest.NewRequestWithContext(t.Context(), "GET", "/?"+q, nil))
		require.Error(t, err, q)
	}
}
