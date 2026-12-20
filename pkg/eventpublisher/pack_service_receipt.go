package eventpublisher

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"strings"

	"github.com/reireirei/yabanin/internal/packfile"
)

// PackServiceOutcome is the fixed outcome of one pack service hop. Every value
// has a gateway producer; a value nothing produces is refused, not stored.
type PackServiceOutcome string

const (
	// PackServiceCheckedMatch: the service answered with a validated result carrying findings.
	PackServiceCheckedMatch PackServiceOutcome = "checked/match"
	// PackServiceCheckedNoMatch: the service answered with a validated result without findings.
	PackServiceCheckedNoMatch PackServiceOutcome = "checked/no-match"
	// PackServiceBlocked: the gateway refused the send before anything could be disclosed.
	PackServiceBlocked PackServiceOutcome = "blocked"
	// PackServiceDegraded: an attempt ended without a validated answer.
	PackServiceDegraded PackServiceOutcome = "degraded"
)

// ErrInvalidPackServiceReceipt rejects text that is not exactly the typed receipt.
// It names no member or value, so a rejected payload cannot leak through logs.
var ErrInvalidPackServiceReceipt = errors.New("invalid pack service receipt")

// packServicePriceUnit is the only metering axis a pack service hop is priced on.
const packServicePriceUnit = "per_character"

// PackServiceReceipt is the content-free record of one pack service hop: its
// fixed outcome, the binding identity that served it and the price facts
// pinned at dispatch. It never carries the sealed request, the reply or a finding.
type PackServiceReceipt struct {
	Outcome     PackServiceOutcome `json:"outcome"`
	ServiceID   string             `json:"service_id"`
	Target      string             `json:"target"`
	Revision    string             `json:"revision"`
	PriceUnit   string             `json:"unit"`
	Quantity    int                `json:"quantity"`
	PriceDigest string             `json:"price_digest"`
	PriceAsOf   string             `json:"price_as_of"`
	CostStatus  string             `json:"cost_status"`
}

// ParsePackServiceReceipt decodes a wire or stored receipt. Every member is
// required; unknown members, duplicate or case-variant names, wrong types and
// values outside the receipt contract are rejected rather than ignored.
func ParsePackServiceReceipt(text string) (PackServiceReceipt, error) {
	var receipt PackServiceReceipt
	if jsonv2.Unmarshal([]byte(text), &receipt, jsonv2.RejectUnknownMembers(true)) != nil || !receipt.valid() {
		return PackServiceReceipt{}, ErrInvalidPackServiceReceipt
	}
	return receipt, nil
}

// encoded renders the receipt in its canonical wire form.
func (r PackServiceReceipt) encoded() (string, error) {
	encoded, err := json.Marshal(r)
	return string(encoded), err
}

// valid reports whether the outcome and every member satisfy the receipt contract.
func (r PackServiceReceipt) valid() bool {
	switch r.Outcome {
	case PackServiceCheckedMatch, PackServiceCheckedNoMatch, PackServiceBlocked, PackServiceDegraded:
		return r.validFacts()
	}
	return false
}

func (r PackServiceReceipt) validFacts() bool {
	digest, pinned := strings.CutPrefix(r.PriceDigest, "sha256:")
	return packfile.ValidID(r.ServiceID) && packfile.ValidID(r.Target) && packfile.ValidID(r.Revision) &&
		r.PriceUnit == packServicePriceUnit && r.Quantity > 0 && pinned && packfile.ValidDigest(digest) &&
		ValidPackServicePriceAsOf(r.PriceAsOf) && (r.CostStatus == "priced" || r.CostStatus == "unknown_price")
}

// ValidPackServicePriceAsOf reports whether a snapshot date is exactly
// YYYY-MM-DD, the only form a receipt carries. A paid hop priced from any other
// date must be refused before the send, because its receipt cannot commit after it.
func ValidPackServicePriceAsOf(asOf string) bool { return canonicalPeriod(asOf, "2006-01-02") }

func (r PackServiceReceipt) checked() bool {
	return r.Outcome == PackServiceCheckedMatch || r.Outcome == PackServiceCheckedNoMatch
}

// matchesTerminal reports whether the receipt describes this event's hop: the
// endpoint names the service, the cost status agrees, and a checked outcome
// rides only a priced completion exactly as an unchecked one rides only an
// unpriced failure.
func (r PackServiceReceipt) matchesTerminal(event *Event) bool {
	if event.Endpoint != "pack_service" || r.CostStatus != event.CostStatus {
		return false
	}
	if r.checked() {
		return event.packServiceCompleted()
	}
	return event.packServiceFailed()
}

func (event *Event) packServiceCompleted() bool {
	return event.EventType == "request.completed" && event.CostStatus == "priced" && event.StatusCode == http.StatusOK
}

func (event *Event) packServiceFailed() bool {
	gatewayStatus := event.StatusCode == http.StatusBadGateway || event.StatusCode == http.StatusGatewayTimeout
	return event.EventType == "request.failed" && event.CostStatus == "unknown_price" && event.EstimatedCostUSD == 0 && gatewayStatus
}
