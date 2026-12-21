package profile

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"slices"
	"unicode/utf8"
)

// ServiceResultError classifies rejected replies without exposing reply contents.
type ServiceResultError string

func (e ServiceResultError) Error() string { return string(e) }

// Each result error names the rule a reply broke, never the reply itself.
const (
	ErrServiceResultVersion  ServiceResultError = "service result revision does not match binding"
	ErrServiceResultSchema   ServiceResultError = "service result does not match pinned schema or finding types"
	ErrServiceResultSpan     ServiceResultError = "service result contains an invalid span"
	ErrServiceResultOverflow ServiceResultError = "service result exceeds reply byte or finding count limit"
)

type serviceSpan struct {
	Field      string
	Start, End int
	Type       string
}

// ValidateServiceReply proves a reply against the declaration's pinned schemas,
// the binding revision and the projected text. found reports a valid reply that
// carries findings; err is non-nil for every reply that proves nothing.
func ValidateServiceReply(body []byte, d ServiceDecl, revision, projectedText string, allowedTypes []string, bindingReplyByteCap int) (found bool, err error) {
	s, err := CompileServiceSchemas(d)
	if err != nil {
		return false, err
	}
	spans, err := decodeServiceResult(body, s, d, revision, projectedText, allowedTypes, bindingReplyByteCap)
	return len(spans) > 0, err
}

// projectedText is the exact string sent under the declared wire field, not the JSON body.
// Only a successful reply can return a non-nil findings slice, including an empty one.
func decodeServiceResult(body []byte, s *ServiceSchemas, d ServiceDecl, revision, projectedText string, allowedTypes []string, bindingReplyByteCap int) ([]serviceSpan, error) {
	capBytes := min(d.ReplyByteCap, bindingReplyByteCap)
	if capBytes <= 0 || len(body) > capBytes || d.ReplyByteCap > 1<<20 {
		return nil, ErrServiceResultOverflow
	}
	if s == nil || s.output == nil || s.outputPin != d.Output || s.inputPin != d.Input {
		return nil, ErrServiceResultSchema
	}
	findings, err := decodeServiceResultEnvelope(body, revision)
	if err != nil {
		return nil, err
	}
	return validateServiceSpans(findings, s.output.properties["findings"].maxItems, d.Projection.Wire, projectedText, allowedTypes)
}

func decodeServiceResultEnvelope(body []byte, revision string) (jsontext.Value, error) {
	var reply struct {
		Revision *string        `json:"revision"`
		Findings jsontext.Value `json:"findings"`
	}
	if strict(body, &reply) != nil || reply.Revision == nil || reply.Findings.Kind() != '[' {
		return nil, ErrServiceResultSchema
	}
	if revision == "" || *reply.Revision != revision {
		return nil, ErrServiceResultVersion
	}
	return reply.Findings, nil
}

// findings is the explicit JSON array from the strict envelope; decode only up to its schema limit.
func validateServiceSpans(findings jsontext.Value, maxItems int, field, text string, allowedTypes []string) ([]serviceSpan, error) {
	if !utf8.ValidString(text) {
		return nil, ErrServiceResultSpan
	}
	dec := jsontext.NewDecoder(bytes.NewReader(findings))
	open, err := dec.ReadToken()
	if err != nil || open.Kind() != '[' {
		return nil, ErrServiceResultSchema
	}
	spans := make([]serviceSpan, 0)
	for dec.PeekKind() != ']' {
		if len(spans) >= maxItems {
			return nil, ErrServiceResultOverflow
		}
		span, err := decodeServiceSpan(dec)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(allowedTypes, span.Type) {
			return nil, ErrServiceResultSchema
		}
		if !span.valid(field, text) {
			return nil, ErrServiceResultSpan
		}
		spans = append(spans, span)
	}
	return spans, nil
}

func decodeServiceSpan(dec *jsontext.Decoder) (serviceSpan, error) {
	var wire struct {
		Field *string `json:"field"`
		Start *int    `json:"start"`
		End   *int    `json:"end"`
		Type  *string `json:"type"`
	}
	if err := jsonv2.UnmarshalDecode(dec, &wire, jsonv2.RejectUnknownMembers(true)); err != nil {
		return serviceSpan{}, ErrServiceResultSchema
	}
	if wire.Field == nil || wire.Start == nil || wire.End == nil || wire.Type == nil {
		return serviceSpan{}, ErrServiceResultSchema
	}
	return serviceSpan{Field: *wire.Field, Start: *wire.Start, End: *wire.End, Type: *wire.Type}, nil
}

func (s serviceSpan) valid(field, text string) bool {
	if s.Field != field || s.Start < 0 || s.Start >= s.End || s.End > len(text) {
		return false
	}
	return utf8.RuneStart(text[s.Start]) && (s.End == len(text) || utf8.RuneStart(text[s.End]))
}
