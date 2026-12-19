package adminstore

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShapeRoutingFlowPageKeepsWindowCoverage(t *testing.T) {
	counts := RoutingFlowCounts{TerminalRows: 8, AttributedRows: 2, UnattributedRows: 6}
	row := RoutingFlowRow{Attribution: "client_terminal", RoutingFlowCounts: RoutingFlowCounts{TerminalRows: 1, AttributedRows: 1}}
	page := shapeRoutingFlowPage(RoutingFlowQuery{Limit: 1, Offset: 4}, []RoutingFlowRow{row, {Attribution: "late"}}, counts)
	require.Equal(t, []RoutingFlowRow{row}, page.Rows)
	require.NotNil(t, page.NextOffset)
	assert.Equal(t, int64(5), *page.NextOffset)
	assert.Equal(t, counts, page.Coverage.RoutingFlowCounts)
	require.NotNil(t, page.Coverage.AttributionShare)
	assert.InDelta(t, 0.25, *page.Coverage.AttributionShare, 0)
	assert.False(t, page.Coverage.ClientCallsExact)
	assert.Equal(t, "not_recorded", page.Coverage.ProviderIdentity)
}

func TestShapeRoutingFlowPageRendersEmptyAndUnknown(t *testing.T) {
	page := shapeRoutingFlowPage(RoutingFlowQuery{Limit: 1}, nil, RoutingFlowCounts{})
	assert.NotNil(t, page.Rows)
	assert.Empty(t, page.Rows)
	assert.Nil(t, page.Coverage.AttributionShare)
	assert.Nil(t, page.NextOffset)

	rows := []RoutingFlowRow{{Attribution: "terminal_unknown", RoutingFlowCounts: RoutingFlowCounts{TerminalRows: 1, UnattributedRows: 1}}}
	page = shapeRoutingFlowPage(RoutingFlowQuery{Limit: 1}, rows, rows[0].RoutingFlowCounts)
	assert.Nil(t, page.NextOffset, "a full page without lookahead is final")
	require.NotNil(t, page.Coverage.AttributionShare)
	assert.Zero(t, *page.Coverage.AttributionShare, "known zero is distinct from empty coverage")
	wire, err := json.Marshal(page.Rows[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"agent_id":null,"route":null,"model_requested":null,"model_used":null,"provider":null,
		"attribution":"terminal_unknown","terminal_rows":1,"attributed_rows":0,"unattributed_rows":1}`, string(wire))
}
