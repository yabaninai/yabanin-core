package eventpublisher

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/reireirei/yabanin/pkg/attemptmeta"
)

var terminalFieldSchema = (&Event{}).terminalFields("", "")

// DecodeTerminalAccounting reconstructs the Redis scalar map from committed
// facts. The admitted keys are authoritative and the producer defines the schema.
func DecodeTerminalAccounting(data []byte, invocationID, orgID string) (map[string]any, error) {
	raw, err := terminalScalars(data)
	if err != nil {
		return nil, fmt.Errorf("decode terminal accounting: %w", err)
	}
	capture, present := raw[attemptmeta.Field]
	delete(raw, attemptmeta.Field)
	legacy, err := terminalFactsShape(raw)
	if err != nil {
		return nil, err
	}
	fields := make(map[string]any, len(raw))
	if present {
		fields[attemptmeta.Field] = ""
		if capture != nil {
			fields[attemptmeta.Field] = *capture
		}
	}
	for key := range terminalFieldSchema {
		v := raw[key]
		if v == nil {
			return nil, fmt.Errorf("missing terminal accounting scalar %s", key)
		}
		if !validAccountingScalar(key, *v) {
			return nil, fmt.Errorf("invalid terminal accounting scalar %s", key)
		}
		fields[key] = *v
	}
	if err := checkStoredAttribution(raw, invocationID, orgID); err != nil {
		return nil, err
	}
	if err := checkStoredReceipt(raw, legacy); err != nil {
		return nil, err
	}
	return fields, nil
}

func terminalScalars(data []byte) (map[string]*string, error) {
	var fields map[string]*string
	err := json.Unmarshal(data, &fields)
	if err == nil {
		return fields, nil
	}
	// Only a non-string attempt capture is recoverable. Revalidate every
	// other scalar rather than trusting a partially unmarshaled accounting map.
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil || raw[attemptmeta.Field] == nil {
		return nil, err
	}
	fields = make(map[string]*string, len(raw))
	fields[attemptmeta.Field] = nil
	delete(raw, attemptmeta.Field)
	for k, v := range raw {
		var scalar *string
		if err := json.Unmarshal(v, &scalar); err != nil {
			return nil, err
		}
		fields[k] = scalar
	}
	return fields, nil
}

// terminalFactsShape admits the current keyset and the one committed before
// the pack service receipt, which lacks exactly that member, and completes a
// legacy map with the missing empty receipt.
func terminalFactsShape(raw map[string]*string) (bool, error) {
	switch len(raw) {
	case len(terminalFieldSchema):
		return false, nil
	case len(terminalFieldSchema) - 1:
		if _, present := raw["pack_service"]; !present {
			raw["pack_service"] = new(string)
			return true, nil
		}
	}
	return false, errors.New("unexpected terminal accounting field count")
}

// checkStoredReceipt re-derives the stored receipt as canonical text and binds
// it to its row. Only a row written before the receipt existed may name a pack
// service hop without one.
func checkStoredReceipt(raw map[string]*string, legacy bool) error {
	text := *raw["pack_service"]
	if text == "" {
		if !legacy && *raw["endpoint"] == "pack_service" {
			return errors.New("pack service terminal facts lack a receipt")
		}
		return nil
	}
	receipt, err := ParsePackServiceReceipt(text)
	if err != nil {
		return err
	}
	if encoded, _ := receipt.encoded(); encoded != text || !receipt.matchesRow(raw) {
		return ErrInvalidPackServiceReceipt
	}
	return nil
}

// matchesRow checks the receipt against the terminal scalars stored beside it.
// DecodeTerminalAccounting has validated those scalars, so the parses cannot fail.
func (r PackServiceReceipt) matchesRow(row map[string]*string) bool {
	status, _ := strconv.ParseInt(*row["status_code"], 10, 64)
	cost, _ := strconv.ParseFloat(*row["estimated_cost_usd"], 64)
	return r.matchesTerminal(&Event{Endpoint: *row["endpoint"], EventType: *row["event_type"], CostStatus: *row["cost_status"], StatusCode: status, EstimatedCostUSD: cost})
}
func validAccountingScalar(key, value string) bool {
	switch key {
	case "used_org_key":
		return value == "" || value == "true"
	case "ts":
		return canonicalIntegerAtLeast(value, 1)
	case "estimated_cost_usd", "resale_cost_usd":
		return canonicalTerminalCost(value, validSettlementQuote)
	case "counterfactual_cost_usd":
		return canonicalTerminalCost(value, validCounterfactualCost)
	case "tokens_in", "tokens_out", "cache_read_tokens", "cache_creation_tokens", "status_code", "duration_ms", "first_token_ms", "attempt_count", "retry_count":
		return canonicalIntegerAtLeast(value, 0)
	case "event_type":
		return isTerminalEventType(value)
	}
	return true
}

func canonicalTerminalCost(value string, valid func(float64) bool) bool {
	n, err := strconv.ParseFloat(value, 64)
	return err == nil && valid(n) && strconv.FormatFloat(n, 'f', -1, 64) == value
}

func canonicalIntegerAtLeast(value string, minimum int64) bool {
	n, err := strconv.ParseInt(value, 10, 64)
	return err == nil && n >= minimum && strconv.FormatInt(n, 10) == value
}

func checkStoredAttribution(raw map[string]*string, id, org string) error {
	if !validInvocationID(id) || org == "" || *raw["invocation_id"] != id || *raw["org_id"] != org {
		return errors.New("terminal accounting does not match admission")
	}
	ev := Event{OrgID: org, TeamID: *raw["team_id"], AgentID: *raw["agent_id"], SessionKeyID: *raw["session_key_id"], Reservations: *raw["reservations"]}
	reservations, err := ev.terminalReservations()
	if err != nil || reservations != ev.Reservations {
		return errors.New("invalid stored terminal reservations")
	}
	return nil
}
