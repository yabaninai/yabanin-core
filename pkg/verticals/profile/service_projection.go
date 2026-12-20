package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/verticals"
)

const (
	textInputSchemaID     = "service.text-input.v1"
	textInputSchemaDigest = "190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"
	textInputSchemaDoc    = `{"$id":"service.text-input.v1","type":"object","properties":{"text":{"type":"string"}},"required":["text"],"additionalProperties":false}`
	findingsSchemaID      = "service.findings.v1"
	findingsSchemaDigest  = "2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"
	findingsSchemaDoc     = `{"$id":"service.findings.v1","type":"object","properties":{"revision":{"type":"string"},"findings":{"type":"array","maxItems":64,"items":{"type":"object","properties":{"field":{"type":"string"},"start":{"type":"integer"},"end":{"type":"integer"},"type":{"type":"string"}},"required":["field","start","end","type"],"additionalProperties":false}}},"required":["revision","findings"],"additionalProperties":false}`
)

// ProjectionError names the rule that rejected a service schema or projection.
type ProjectionError string

func (e ProjectionError) Error() string { return string(e) }

// Projection errors never echo the submitted text.
const (
	ErrProjectionOverflow     ProjectionError = "service projection exceeds byte cap"
	ErrProjectionMissingField ProjectionError = "service projection missing string field"
	ErrProjectionDuplicateKey ProjectionError = "service schema duplicate key"
	ErrProjectionReference    ProjectionError = "service schema references forbidden"
	ErrProjectionInputSchema  ProjectionError = "unsupported service input schema pin"
	ErrProjectionOutputSchema ProjectionError = "unsupported service output schema pin"
)

// ServiceSchemas is the compiled pair of pinned schemas a service declaration admits.
type ServiceSchemas struct {
	inputPin, outputPin SchemaPin
	input, output       *serviceSchemaNode
}

type serviceSchemaNode struct {
	kind       string
	properties map[string]*serviceSchemaNode
	required   map[string]bool
	items      *serviceSchemaNode
	maxItems   int
}

// CompileServiceSchemas accepts exactly the pinned input and output schemas
// and returns their compiled forms.
func CompileServiceSchemas(d ServiceDecl) (*ServiceSchemas, error) {
	if d.Input != (SchemaPin{ID: textInputSchemaID, SHA256: textInputSchemaDigest}) {
		return nil, ErrProjectionInputSchema
	}
	if d.Output != (SchemaPin{ID: findingsSchemaID, SHA256: findingsSchemaDigest}) {
		return nil, ErrProjectionOutputSchema
	}
	input, err := compilePinnedSchema(d.Input, textInputSchemaDoc)
	if err != nil {
		return nil, err
	}
	output, err := compilePinnedSchema(d.Output, findingsSchemaDoc)
	if err != nil {
		return nil, err
	}
	return &ServiceSchemas{d.Input, d.Output, input, output}, nil
}

func compilePinnedSchema(pin SchemaPin, doc string) (*serviceSchemaNode, error) {
	if len(doc) > 64<<10 {
		return nil, ErrInvalid
	}
	sum := sha256.Sum256([]byte(doc))
	if hex.EncodeToString(sum[:]) != pin.SHA256 {
		return nil, ErrDigestMismatch
	}
	var root map[string]jsontext.Value
	if err := decodeSchema([]byte(doc), &root); err != nil {
		return nil, err
	}
	var id string
	if jsonv2.Unmarshal(root["$id"], &id) != nil || id != pin.ID || id == "" {
		return nil, ErrInvalid
	}
	delete(root, "$id")
	node, err := compileNode(root, 0)
	if err != nil {
		return nil, err
	}
	if node.kind != "object" {
		return nil, ErrInvalid
	}
	return node, nil
}

func decodeSchema(doc []byte, dst any) error {
	err := jsonv2.Unmarshal(doc, dst, jsonv2.RejectUnknownMembers(true))
	if errors.Is(err, jsontext.ErrDuplicateName) {
		return ErrProjectionDuplicateKey
	}
	if err != nil {
		return ErrInvalid
	}
	return nil
}

func compileChild(raw jsontext.Value, depth int) (*serviceSchemaNode, error) {
	var members map[string]jsontext.Value
	if err := decodeSchema(raw, &members); err != nil {
		return nil, err
	}
	return compileNode(members, depth)
}

func compileNode(m map[string]jsontext.Value, depth int) (*serviceSchemaNode, error) {
	if depth > 4 {
		return nil, ErrInvalid
	}
	if _, ref := m["$ref"]; ref {
		return nil, ErrProjectionReference
	}
	var kind string
	if err := decodeSchema(m["type"], &kind); err != nil {
		return nil, err
	}
	n := &serviceSchemaNode{kind: kind}
	switch kind {
	case "object":
		return n.compileObject(m, depth)
	case "array":
		return n.compileArray(m, depth)
	case "boolean", "integer", "string":
		if len(m) == 1 {
			return n, nil
		}
	}
	return nil, ErrInvalid
}

func (n *serviceSchemaNode) compileArray(m map[string]jsontext.Value, depth int) (*serviceSchemaNode, error) {
	if len(m) != 3 || decodeSchema(m["maxItems"], &n.maxItems) != nil || n.maxItems < 1 || n.maxItems > 256 {
		return nil, ErrInvalid
	}
	items, err := compileChild(m["items"], depth+1)
	if err != nil {
		return nil, err
	}
	n.items = items
	return n, nil
}

func (n *serviceSchemaNode) compileObject(m map[string]jsontext.Value, depth int) (*serviceSchemaNode, error) {
	if len(m) != 4 || string(m["additionalProperties"]) != "false" {
		return nil, ErrInvalid
	}
	var fields map[string]jsontext.Value
	if decodeSchema(m["properties"], &fields) != nil || len(fields) == 0 || len(fields) > 64 {
		return nil, ErrInvalid
	}
	n.properties = make(map[string]*serviceSchemaNode, len(fields))
	for name, raw := range fields {
		if !wireField.MatchString(name) {
			return nil, ErrInvalid
		}
		child, err := compileChild(raw, depth+1)
		if err != nil {
			return nil, err
		}
		n.properties[name] = child
	}
	return n.compileRequired(m["required"])
}

func (n *serviceSchemaNode) compileRequired(raw jsontext.Value) (*serviceSchemaNode, error) {
	var names []string
	if decodeSchema(raw, &names) != nil || names == nil {
		return nil, ErrInvalid
	}
	n.required = make(map[string]bool, len(names))
	for _, name := range names {
		if n.required[name] || n.properties[name] == nil {
			return nil, ErrInvalid
		}
		n.required[name] = true
	}
	return n, nil
}

// ProjectInput seals the declared prompt field within both the declaration and resolved binding byte caps.
func (s *ServiceSchemas) ProjectInput(d ServiceDecl, in verticals.Request, bindingRequestByteCap int) ([]byte, error) {
	if s == nil || s.input == nil || s.inputPin != d.Input || s.outputPin != d.Output {
		return nil, ErrDigestMismatch
	}
	if !d.Projection.valid() {
		return nil, ErrInvalid
	}
	if in.Prompt == "" {
		return nil, ErrProjectionMissingField
	}
	capBytes := min(d.RequestByteCap, bindingRequestByteCap)
	if capBytes <= 0 || d.RequestByteCap > 1<<20 || len(in.Prompt) > capBytes {
		return nil, ErrProjectionOverflow
	}
	return s.input.sealString(d.Projection.Wire, in.Prompt, capBytes)
}

func (n *serviceSchemaNode) sealString(name, value string, capBytes int) ([]byte, error) {
	if !utf8.ValidString(value) {
		return nil, ErrInvalid
	}
	body, err := jsonv2.Marshal(map[string]string{name: value}, jsonv2.Deterministic(true))
	if err != nil {
		return nil, ErrInvalid
	}
	if len(body) > capBytes {
		return nil, ErrProjectionOverflow
	}
	if err := n.validateStringObject(body); err != nil {
		return nil, err
	}
	return body, nil
}

func (n *serviceSchemaNode) validateStringObject(body []byte) error {
	var fields map[string]jsontext.Value
	if err := decodeSchema(body, &fields); err != nil {
		return err
	}
	for name, value := range fields {
		field := n.properties[name]
		if field == nil || field.kind != "string" || value.Kind() != '"' {
			return ErrInvalid
		}
	}
	for name := range n.required {
		if _, present := fields[name]; !present {
			return ErrProjectionMissingField
		}
	}
	return nil
}
