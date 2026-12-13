package handlers

// Strict decoding of the dimensional POST bodies. A plain json.Decoder
// stops after the first JSON value and repairs what it reads (an invalid
// byte becomes U+FFFD, a repeated key overwrites), and it binds a key that
// equals a field name only case-insensitively, so a second document, a
// repaired name or a shadowing alias would travel unnoticed. The whole
// wire-limited body is therefore walked as exactly one object against the
// schema of the destination type before it is decoded.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

var errNotOneJSONObject = errors.New("request body must hold exactly one JSON object")

const maxDimensionalJSONDepth = 8

// jsonSchema is what the walk knows about one value: the members an object
// spells exactly as the typed decoder reads them, and the element schema
// of an array, with its cap where one is set. A value without either is
// opaque and is only walked for structure.
type jsonSchema struct {
	members  map[string]*jsonSchema
	elem     *jsonSchema
	kind     reflect.Kind
	maxItems int
	cappedAs string
	instant  bool
}

// capped bounds an array to max elements; what names it in the refusal,
// for example "components per delivery".
func (s *jsonSchema) capped(max int, what string) *jsonSchema {
	s.maxItems, s.cappedAs = max, what
	return s
}

var jsonInstantType = reflect.TypeFor[time.Time]()
var jsonDecimalType = reflect.TypeFor[dimensions.Decimal]()

// jsonSchemaOf describes the value v, or nil to leave names unchecked.
func jsonSchemaOf(v any) *jsonSchema {
	return schemaOfType(reflect.TypeOf(v))
}

// schemaOfType lists the members the typed decoder binds for a struct, the
// elements of an array, and marks a time.Time, which a string converts to.
func schemaOfType(t reflect.Type) *jsonSchema {
	if t == nil {
		return nil
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == jsonInstantType:
		return &jsonSchema{kind: reflect.String, instant: true}
	case t == jsonDecimalType:
		return &jsonSchema{kind: reflect.String}
	case t.Kind() == reflect.Struct:
		s := schemaOfStruct(t)
		s.kind = t.Kind()
		return s
	case t.Kind() == reflect.Slice, t.Kind() == reflect.Array:
		return &jsonSchema{kind: t.Kind(), elem: schemaOfType(t.Elem())}
	}
	return &jsonSchema{kind: t.Kind()}
}

// schemaOfStruct lists the exported fields under the names the typed
// decoder binds them to. A struct without such a field, a type with its
// own unmarshalling for example, is an opaque value.
func schemaOfStruct(t reflect.Type) *jsonSchema {
	s := &jsonSchema{members: map[string]*jsonSchema{}}
	for i := 0; i < t.NumField(); i++ {
		addSchemaField(s.members, t.Field(i))
	}
	if len(s.members) == 0 {
		return &jsonSchema{}
	}
	return s
}

// addSchemaField contributes one field, or the fields of an embedded
// struct without a tag, which the typed decoder flattens.
func addSchemaField(members map[string]*jsonSchema, f reflect.StructField) {
	if !f.IsExported() {
		return
	}
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "-" {
		return
	}
	if name == "" && f.Anonymous {
		embedded := schemaOfType(f.Type)
		for name, member := range embedded.members {
			members[name] = member
		}
		return
	}
	if name == "" {
		name = f.Name
	}
	members[name] = schemaOfType(f.Type)
}

// jsonFrame is one open container of the token walk: an object collects
// its keys, once it has one, and remembers the schema of the value the
// next token must supply.
type jsonFrame struct {
	object     bool
	keys       map[string]struct{}
	awaitValue bool
	schema     *jsonSchema
	value      *jsonSchema
	count      int
	key        string
}

func newJSONFrame(object bool, schema *jsonSchema) *jsonFrame {
	return &jsonFrame{object: object, schema: schema}
}

// expected returns the schema of the value the container receives next:
// the member its last key named, or for an array every element.
func (f *jsonFrame) expected() *jsonSchema {
	if f.object {
		return f.value
	}
	if f.schema == nil {
		return nil
	}
	return f.schema.elem
}

// checkStrictJSON reports the first thing a lenient decode would silently
// accept in raw: bytes or escapes that decoding would replace, a repeated
// key at any depth, a key that is not the exact member name of schema, or
// anything other than one top-level object.
func checkStrictJSON(raw []byte, schema *jsonSchema) error {
	if !utf8.Valid(raw) {
		return errors.New("request body must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return walkJSONObject(dec, raw, schema)
}

func walkJSONObject(dec *json.Decoder, raw []byte, schema *jsonSchema) error {
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errNotOneJSONObject
	}
	stack := []*jsonFrame{newJSONFrame(true, schema)}
	for len(stack) > 0 {
		before := dec.InputOffset()
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("malformed JSON body: %w", err)
		}
		if err := acceptJSONToken(&stack, raw[before:dec.InputOffset()], tok); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errNotOneJSONObject
	}
	return nil
}

func acceptJSONToken(stack *[]*jsonFrame, raw []byte, tok json.Token) error {
	top := (*stack)[len(*stack)-1]
	if d, ok := tok.(json.Delim); ok && (d == '}' || d == ']') {
		*stack = (*stack)[:len(*stack)-1]
		return nil
	}
	if !top.object {
		if err := countJSONElement(top); err != nil {
			return err
		}
	}
	switch t := tok.(type) {
	case json.Delim:
		return acceptJSONDelim(stack, top, t)
	case string:
		return acceptJSONString(top, raw, t)
	default:
		top.awaitValue = false
	}
	return nil
}

// countJSONElement accounts one element of an array against its cap, so
// the walk refuses at the first element too many and the typed decode
// never allocates a struct per element of an oversized array.
func countJSONElement(frame *jsonFrame) error {
	frame.count++
	if frame.schema != nil && frame.schema.maxItems > 0 && frame.count > frame.schema.maxItems {
		return fmt.Errorf("at most %d %s", frame.schema.maxItems, frame.schema.cappedAs)
	}
	return nil
}

// acceptJSONDelim opens a nested container on { and [, which is always a
// value of the container above, under the schema that position expects.
func acceptJSONDelim(stack *[]*jsonFrame, top *jsonFrame, d json.Delim) error {
	want := top.expected()
	if want != nil && !jsonContainerMatches(want.kind, d) {
		return fmt.Errorf("JSON container has the wrong shape for this value")
	}
	if len(*stack) >= maxDimensionalJSONDepth {
		return fmt.Errorf("JSON nesting exceeds %d containers", maxDimensionalJSONDepth)
	}
	top.awaitValue = false
	*stack = append(*stack, newJSONFrame(d == '{', containerSchema(want, d == '{')))
	return nil
}

func jsonContainerMatches(kind reflect.Kind, delimiter json.Delim) bool {
	if delimiter == '{' {
		return kind == reflect.Struct || kind == reflect.Map || kind == reflect.Interface
	}
	return kind == reflect.Slice || kind == reflect.Array || kind == reflect.Interface
}

// containerSchema keeps of want only what the walk can check for a
// container of the given kind: an object needs named members, an array an
// element schema.
func containerSchema(want *jsonSchema, object bool) *jsonSchema {
	switch {
	case want == nil:
		return nil
	case object && len(want.members) > 0:
		return want
	case !object && want.elem != nil:
		return want
	}
	return nil
}

// acceptJSONString treats a string as a key while its object expects one
// and as a value otherwise. raw is the text the token consumed, separators
// included. A key is compared by its decoded text, so two spellings of one
// key ("a" and "\u0061") count as the repeated key a decoder makes of them,
// and it must spell a member exactly, because the typed decoder would also
// bind a key that differs from the name only in case.
func acceptJSONString(top *jsonFrame, raw []byte, s string) error {
	if i := bytes.IndexByte(raw, '\\'); i >= 0 {
		if err := checkJSONEscapes(raw[i:]); err != nil {
			return err
		}
	}
	if !top.object || top.awaitValue {
		top.awaitValue = false
		return acceptJSONInstant(top.expected(), top.key, s)
	}
	if noteJSONKey(top, s) {
		return fmt.Errorf("duplicate JSON key %q", s)
	}
	top.awaitValue = true
	top.key = s
	return expectJSONMember(top, s)
}

// noteJSONKey reports whether s already keyed the object and records it
// otherwise. The key set is created with the first key: an object without
// keys, of which a large body can hold hundreds of thousands, then costs
// no map.
func noteJSONKey(top *jsonFrame, s string) bool {
	if top.keys == nil {
		top.keys = map[string]struct{}{}
	}
	_, repeated := top.keys[s]
	top.keys[s] = struct{}{}
	return repeated
}

// acceptJSONInstant refuses an instant that would not convert to time.Time
// exactly: the typed decoder silently drops fraction digits beyond the
// ninth and reads looser spellings than the wire profile.
func acceptJSONInstant(want *jsonSchema, field, s string) error {
	if want != nil && want.instant {
		if err := dimensions.ValidateWireInstant(field, s); err != nil {
			return err
		}
		instant, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return err
		}
		if instant.IsZero() {
			return fmt.Errorf("%s must not be 0001-01-01T00:00:00Z: Go's zero time means unset", field)
		}
	}
	return nil
}

// expectJSONMember names the schema of the value of key s. Under a schema
// a key that is no member is refused, and one that equals a member only
// case-insensitively is told apart from an unknown field.
func expectJSONMember(top *jsonFrame, s string) error {
	if top.schema == nil {
		return nil
	}
	member, ok := top.schema.members[s]
	if ok {
		top.value = member
		return nil
	}
	for name := range top.schema.members {
		if strings.EqualFold(s, name) {
			return fmt.Errorf("JSON key %q is not the exact field name %q", s, name)
		}
	}
	return fmt.Errorf("unknown JSON field %q", s)
}

// checkJSONEscapes refuses a \u escape that decoding would replace with
// U+FFFD: a surrogate that is not immediately followed by its pair half.
// b opens at a backslash of a literal the decoder already accepted, so
// every escape in it is syntactically complete; an escaped backslash is
// skipped as a unit, since the character after it is not an escape marker.
func checkJSONEscapes(b []byte) error {
	for i := 0; i+1 < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		if b[i+1] == '\\' {
			i++
			continue
		}
		if b[i+1] != 'u' {
			continue
		}
		r := jsonHex4(b[i+2:])
		if !utf16.IsSurrogate(r) {
			continue
		}
		if r < 0xDC00 && isLowSurrogateEscape(b[i+6:]) {
			i += 6
			continue
		}
		return fmt.Errorf("request body holds a lone surrogate escape \\u%04X", r)
	}
	return nil
}

// isLowSurrogateEscape reports whether b opens with the \u escape of a
// UTF-16 low surrogate, the second half of a surrogate pair.
func isLowSurrogateEscape(b []byte) bool {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return false
	}
	low := jsonHex4(b[2:])
	return low >= 0xDC00 && low < 0xE000
}

// jsonHex4 returns the value of the four hex digits b opens with, or -1.
func jsonHex4(b []byte) rune {
	if len(b) < 4 {
		return -1
	}
	v, err := strconv.ParseUint(string(b[:4]), 16, 16)
	if err != nil {
		return -1
	}
	return rune(uint16(v))
}
