package eventpublisher

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// legacyTerminalRow is a terminal facts row exactly as committed before the
// pack service receipt existed: the pre-receipt keyset, no receipt member.
const legacyTerminalRow = `{"ab_group":"","agent_id":"","api_key_id":"41","attempt_count":"0","cache_creation_tokens":"0","cache_hit_type":"","cache_read_tokens":"0","counterfactual_cost_usd":"0","cost_status":"priced","duration_ms":"0","endpoint":"","estimated_cost_usd":"0.000032","event_type":"request.completed","first_token_ms":"0","invocation_id":"e014bc0e-48c8-4e81-bf3a-3efaedc60a2d","model_requested":"","model_used":"","org_id":"org-a","prompt_hash":"","request_id":"shared-client-id","resale_cost_usd":"0.000037","reservations":"","retry_count":"0","session_id":"","session_key_id":"52","status_code":"200","task_id":"","team_id":"team-a","termination":"completed","tier_used":"","tokens_in":"7","tokens_out":"3","ts":"1777712345678","usage_source":"provider","used_org_key":"","user_id":"user-a"}`

const receiptPriceDigest = "sha256:190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"

const receiptFacts = `"service_id":"sample-service","target":"sample-node","revision":"v1","unit":"per_character","quantity":4,"price_digest":"` + receiptPriceDigest + `","price_as_of":"2026-12-19"`

// receiptLiterals is the hand-written wire form of every fixed outcome.
var receiptLiterals = map[PackServiceOutcome]string{
	PackServiceCheckedMatch:   `{"outcome":"checked/match",` + receiptFacts + `,"cost_status":"priced"}`,
	PackServiceCheckedNoMatch: `{"outcome":"checked/no-match",` + receiptFacts + `,"cost_status":"priced"}`,
	PackServiceBlocked:        `{"outcome":"blocked",` + receiptFacts + `,"cost_status":"unknown_price"}`,
	PackServiceDegraded:       `{"outcome":"degraded",` + receiptFacts + `,"cost_status":"unknown_price"}`,
}

func TestDecodeTerminalAccountingAcceptsRowsBeforeReceipt(t *testing.T) {
	got, err := DecodeTerminalAccounting([]byte(legacyTerminalRow), invocationFixtureID, "org-a")
	require.NoError(t, err)
	require.Equal(t, "7", got["tokens_in"])
	require.Equal(t, "0.000032", got["estimated_cost_usd"])
	require.Equal(t, "shared-client-id", got["request_id"])
	require.Equal(t, "", got["pack_service"], "a pre-receipt row recovers as carrying no receipt")
}

// packServiceFixture is one consistent hop: the event shape each outcome requires.
func packServiceFixture(outcome PackServiceOutcome) Event {
	event := accountingFixture()
	event.Endpoint = "pack_service"
	event.PackService = &PackServiceReceipt{Outcome: outcome, ServiceID: "sample-service", Target: "sample-node", Revision: "v1",
		PriceUnit: "per_character", Quantity: 4, PriceDigest: receiptPriceDigest, PriceAsOf: "2026-12-19", CostStatus: "priced"}
	if outcome == PackServiceCheckedMatch || outcome == PackServiceCheckedNoMatch {
		return event
	}
	event.EventType, event.CostStatus, event.StatusCode = "request.failed", "unknown_price", 502
	event.EstimatedCostUSD, event.ResaleCostUSD = 0, 0
	event.PackService.CostStatus = "unknown_price"
	return event
}

func TestValidPackServicePriceAsOf(t *testing.T) {
	for date, want := range map[string]bool{
		"2026-12-19":           true,
		"":                     false,
		"2026-12-9":            false,
		"2026-13-40":           false,
		"2026-12-19T00:00:00Z": false,
		"2026-12-19Z":          false,
		"unknown":              false,
	} {
		require.Equal(t, want, ValidPackServicePriceAsOf(date), date)
	}
}

func TestPackServiceReceiptRoundTrip(t *testing.T) {
	for outcome, literal := range receiptLiterals {
		t.Run(string(outcome), func(t *testing.T) {
			receipt, err := ParsePackServiceReceipt(literal)
			require.NoError(t, err)
			require.Equal(t, *packServiceFixture(outcome).PackService, receipt)
			encoded, err := json.Marshal(receipt)
			require.NoError(t, err)
			require.Equal(t, literal, string(encoded))
		})
	}
}

// Member order and spacing do not change the typed value; only the stored form is canonical.
func TestPackServiceReceiptIgnoresLayout(t *testing.T) {
	const literal = `{"outcome":"checked/no-match",` + receiptFacts + `,"cost_status":"priced"}`
	reordered := `{"cost_status": "priced", "outcome":"checked/no-match",` + receiptFacts + `}`
	receipt, err := ParsePackServiceReceipt(reordered)
	require.NoError(t, err)
	encoded, err := json.Marshal(receipt)
	require.NoError(t, err)
	require.Equal(t, literal, string(encoded))
}

func TestPackServiceReceiptRejectsMalformed(t *testing.T) {
	const valid = `{"outcome":"checked/no-match",` + receiptFacts + `,"cost_status":"priced"}`
	_, control := ParsePackServiceReceipt(valid)
	require.NoError(t, control)
	for name, text := range map[string]string{
		"empty":                   ``,
		"null":                    `null`,
		"array":                   `[` + valid + `]`,
		"raw text":                `"confidential prompt text"`,
		"raw payload":             `{"text":"confidential"}`,
		"unknown member":          strings.Replace(valid, `}`, `,"payload":"confidential"}`, 1),
		"case variant":            strings.Replace(valid, `"outcome"`, `"Outcome"`, 1),
		"duplicate member":        `{"outcome":"blocked",` + valid[1:],
		"missing member":          strings.Replace(valid, `"revision":"v1",`, ``, 1),
		"null member":             strings.Replace(valid, `"revision":"v1"`, `"revision":null`, 1),
		"wrong type":              strings.Replace(valid, `"quantity":4`, `"quantity":"4"`, 1),
		"fractional quantity":     strings.Replace(valid, `"quantity":4`, `"quantity":4.5`, 1),
		"zero quantity":           strings.Replace(valid, `"quantity":4`, `"quantity":0`, 1),
		"negative quantity":       strings.Replace(valid, `"quantity":4`, `"quantity":-4`, 1),
		"unknown outcome":         strings.Replace(valid, `"checked/no-match"`, `"checked"`, 1),
		"unproduced outcome":      strings.Replace(valid, `"checked/no-match"`, `"unsupported"`, 1),
		"outcome with free text":  strings.Replace(valid, `"checked/no-match"`, `"checked/no-match confidential"`, 1),
		"identity with free text": strings.Replace(valid, `"sample-node"`, `"sample node"`, 1),
		"unknown unit":            strings.Replace(valid, `"per_character"`, `"per_image"`, 1),
		"unprefixed digest":       strings.Replace(valid, `"sha256:`, `"`, 1),
		"uppercase digest":        strings.Replace(valid, receiptPriceDigest, strings.ToUpper(receiptPriceDigest), 1),
		"short as-of":             strings.Replace(valid, `"2026-12-19"`, `"2026-12-9"`, 1),
		"impossible as-of":        strings.Replace(valid, `"2026-12-19"`, `"2026-13-40"`, 1),
		"timestamp as-of":         strings.Replace(valid, `"2026-12-19"`, `"2026-12-19T00:00:00Z"`, 1),
		"unknown cost status":     strings.Replace(valid, `"cost_status":"priced"`, `"cost_status":"legacy"`, 1),
		"trailing data":           strings.Replace(valid, `}`, `} {}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParsePackServiceReceipt(text)
			require.Error(t, err)
		})
	}
}

func TestEventPackServiceReceiptDecodesStrictly(t *testing.T) {
	event := packServiceFixture(PackServiceCheckedNoMatch)
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"pack_service":`+receiptLiterals[PackServiceCheckedNoMatch])
	var decoded Event
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, event.PackService, decoded.PackService)

	var legacy Event
	require.NoError(t, json.Unmarshal([]byte(`{"event_type":"request.completed"}`), &legacy))
	require.Nil(t, legacy.PackService, "an event without the member keeps decoding without a receipt")

	valid := receiptLiterals[PackServiceCheckedMatch]
	for name, member := range map[string]string{
		"null":           `null`,
		"string":         `"checked/match"`,
		"raw text":       `"confidential prompt text"`,
		"array":          `[` + valid + `]`,
		"unknown member": strings.Replace(valid, `}`, `,"text":"confidential"}`, 1),
		"case variant":   strings.Replace(valid, `"revision"`, `"Revision"`, 1),
		"missing member": strings.Replace(valid, `"revision":"v1",`, ``, 1),
		"free text":      strings.Replace(valid, `"sample-node"`, `"other node"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			var decoded Event
			require.Error(t, json.Unmarshal([]byte(`{"event_type":"request.completed","pack_service":`+member+`}`), &decoded))
			require.Nil(t, decoded.PackService)
		})
	}
}

func TestTerminalAccountingCarriesPackServiceReceipt(t *testing.T) {
	for outcome, literal := range receiptLiterals {
		t.Run(string(outcome), func(t *testing.T) {
			event := packServiceFixture(outcome)
			fields, err := event.TerminalAccountingFields()
			require.NoError(t, err)
			require.Equal(t, literal, fields["pack_service"])
			require.Equal(t, "pack_service", fields["endpoint"])
			body, err := json.Marshal(fields)
			require.NoError(t, err)
			require.NotContains(t, string(body), "confidential", "the receipt adds no content to durable facts")
		})
	}
}

func TestTerminalAccountingRejectsTamperedReceipt(t *testing.T) {
	control := packServiceFixture(PackServiceCheckedMatch)
	_, err := control.TerminalAccountingFields()
	require.NoError(t, err, "control: the consistent hop commits")
	for name, tc := range map[string]struct {
		outcome PackServiceOutcome
		change  func(*Event)
	}{
		"failed hop reported checked":     {PackServiceBlocked, func(e *Event) { e.PackService.Outcome = PackServiceCheckedNoMatch }},
		"completed hop reported blocked":  {PackServiceCheckedMatch, func(e *Event) { e.PackService.Outcome = PackServiceBlocked }},
		"completed hop reported degraded": {PackServiceCheckedMatch, func(e *Event) { e.PackService.Outcome = PackServiceDegraded }},
		"receipt cost status differs":     {PackServiceCheckedMatch, func(e *Event) { e.PackService.CostStatus = "unknown_price" }},
		"hop without a receipt":           {PackServiceCheckedMatch, func(e *Event) { e.PackService = nil }},
		"another endpoint":                {PackServiceCheckedMatch, func(e *Event) { e.Endpoint = "chat.completions" }},
		"checked hop with failure status": {PackServiceCheckedMatch, func(e *Event) { e.StatusCode = 502 }},
		"unproven target":                 {PackServiceCheckedMatch, func(e *Event) { e.PackService.Target = "sample node" }},
		"unpinned price":                  {PackServiceCheckedMatch, func(e *Event) { e.PackService.PriceDigest = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			event := packServiceFixture(tc.outcome)
			tc.change(&event)
			got, err := event.TerminalAccountingFields()
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

func TestDecodeTerminalAccountingRecoversExactReceipt(t *testing.T) {
	for outcome, literal := range receiptLiterals {
		t.Run(string(outcome), func(t *testing.T) {
			event := packServiceFixture(outcome)
			fields, err := event.TerminalAccountingFields()
			require.NoError(t, err)
			raw, err := json.Marshal(fields)
			require.NoError(t, err)
			got, err := DecodeTerminalAccounting(raw, event.InvocationID, event.OrgID)
			require.NoError(t, err)
			require.Equal(t, literal, got["pack_service"])
			receipt, err := ParsePackServiceReceipt(literal)
			require.NoError(t, err)
			require.Equal(t, *event.PackService, receipt, "outcome, revision, endpoint and price facts recover exactly")
			require.Len(t, got, len(fields))
			for key, value := range fields {
				require.Equal(t, value, got[key], key)
			}
		})
	}
}

func TestDecodeTerminalAccountingRejectsTamperedReceipt(t *testing.T) {
	event := packServiceFixture(PackServiceCheckedMatch)
	checked := receiptLiterals[PackServiceCheckedMatch]
	encode := func(t *testing.T, change func(map[string]any)) []byte {
		t.Helper()
		fields, err := event.TerminalAccountingFields()
		require.NoError(t, err)
		require.Equal(t, checked, fields["pack_service"])
		row := map[string]any{}
		for key, value := range fields {
			row[key] = value
		}
		change(row)
		raw, err := json.Marshal(row)
		require.NoError(t, err)
		return raw
	}
	raw := encode(t, func(map[string]any) {})
	got, err := DecodeTerminalAccounting(raw, event.InvocationID, event.OrgID)
	require.NoError(t, err, "control: the untampered row decodes")
	require.Equal(t, checked, got["pack_service"])

	for name, change := range map[string]func(map[string]any){
		"outcome swapped":  func(m map[string]any) { m["pack_service"] = receiptLiterals[PackServiceBlocked] },
		"receipt stripped": func(m map[string]any) { m["pack_service"] = "" },
		"raw text":         func(m map[string]any) { m["pack_service"] = "confidential prompt text" },
		"free-form member": func(m map[string]any) {
			m["pack_service"] = strings.Replace(checked, `}`, `,"payload":"confidential"}`, 1)
		},
		"case variant":       func(m map[string]any) { m["pack_service"] = strings.Replace(checked, `"revision"`, `"Revision"`, 1) },
		"non-canonical text": func(m map[string]any) { m["pack_service"] = strings.Replace(checked, `"outcome":`, `"outcome": `, 1) },
		"unknown outcome": func(m map[string]any) {
			m["pack_service"] = strings.Replace(checked, `"checked/match"`, `"cleared"`, 1)
		},
		"row cost status differs":     func(m map[string]any) { m["cost_status"] = "legacy" },
		"row event type differs":      func(m map[string]any) { m["event_type"] = "request.failed" },
		"row status differs":          func(m map[string]any) { m["status_code"] = "502" },
		"receipt on another endpoint": func(m map[string]any) { m["endpoint"] = "chat.completions" },
		"receipt on a null scalar":    func(m map[string]any) { m["pack_service"] = nil },
		"another scalar missing":      func(m map[string]any) { delete(m, "retry_count") },
	} {
		t.Run(name, func(t *testing.T) {
			got, err := DecodeTerminalAccounting(encode(t, change), event.InvocationID, event.OrgID)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}
