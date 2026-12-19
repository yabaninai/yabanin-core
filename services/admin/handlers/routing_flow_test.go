package handlers

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRoutingFlowQueryBounds(t *testing.T) {
	const org = "11111111-1111-4111-8111-111111111111"
	const bounds = "from=2026-09-01T10:00:00Z&to=2026-09-01T11:00:00Z"
	now := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	q, err := parseRoutingFlowQuery(bounds+"&route=chat.completions&model_requested=m%2Fstable&offset=10", org, now)
	require.NoError(t, err)
	assert.Equal(t, org, q.OrgID)
	assert.Equal(t, "m/stable", q.RequestedModel)
	assert.Equal(t, "chat.completions", q.Route)
	assert.Equal(t, int64(10), q.Offset)
	assert.Equal(t, 50, q.Limit)
	assert.Equal(t, time.Hour, q.To.Sub(q.From))
	q, err = parseRoutingFlowQuery(bounds+"&limit=200", org, now)
	require.NoError(t, err)
	assert.Equal(t, 200, q.Limit)
}

func TestParseRoutingFlowQueryRejectsInvalidSelections(t *testing.T) {
	const org = "11111111-1111-4111-8111-111111111111"
	const bounds = "from=2026-09-01T10:00:00Z&to=2026-09-01T11:00:00Z"
	now := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	for name, raw := range map[string]string{
		"zero limit":       bounds + "&limit=0",
		"limit overflow":   bounds + "&limit=201",
		"negative offset":  bounds + "&offset=-1",
		"offset overflow":  bounds + "&offset=9223372036854775808",
		"ignored filter":   bounds + "&provider=test",
		"duplicate scope":  bounds + "&org_id=" + org + "&org_id=other",
		"escaped NUL":      bounds + "&model_used=%00",
		"noncanonical ID":  bounds + "&agent_id=urn:uuid:" + org,
		"unbounded window": "from=2026-01-01T00:00:00Z&to=2026-09-01T11:00:00Z",
		"future end":       "from=2026-09-01T10:00:00Z&to=2026-09-02T00:00:01Z",
		"missing bounds":   "limit=10",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseRoutingFlowQuery(raw, org, now)
			require.Error(t, err)
		})
	}
}
