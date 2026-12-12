package cli

import (
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// fuzzSeedBundle is the number of recorded postures one corpus entry carries.
//
// Before its first generated input, the fuzzing engine runs every corpus
// entry of a target and spends tens of milliseconds on each whatever the
// entry does, while a posture usually replays in about a millisecond: one
// entry per posture would spend most of the target's window on that fixed
// cost. An entry carries up to this many consecutive postures of one set
// instead. The seed replay and the engine's baseline still execute every
// posture with its recorded arguments.
const fuzzSeedBundle = 32

// fuzzSeedRegistrar records one seed set on behalf of a shared fuzz target.
//
// Every `go test -fuzz` invocation relinks the package test binary, so each
// separate fuzz target spends about three seconds of the fixed per-package
// fuzz budget before its first input runs. A seed set keeps the *testing.F
// calls it already makes: Add and Fuzz are recorded for the shared target,
// every other method reaches the real F.
type fuzzSeedRegistrar struct {
	*testing.F
	seeds [][]any
	check any
}

// Add records one seed instead of adding it to the real target's corpus.
func (r *fuzzSeedRegistrar) Add(args ...any) { r.seeds = append(r.seeds, args) }

// Fuzz records the set's fuzz function instead of starting a fuzz run.
func (r *fuzzSeedRegistrar) Fuzz(check any) {
	if r.check != nil {
		r.Fatalf("fuzz seed set registers two fuzz functions: %s and %s",
			fuzzSeedFunctionName(r.check), fuzzSeedFunctionName(check))
	}
	r.check = check
}

// fuzzSeedSet is a recorded seed set: its fuzz function and its seeds.
type fuzzSeedSet struct {
	name  string
	seeds [][]any
	check reflect.Value
}

// fuzzSeedTarget hosts seed sets under one real fuzz target. The postures of
// every set join the corpus as (set index, encoded arguments), up to
// fuzzSeedBundle per entry, and the fuzz function hands each input to its
// set's own fuzz function once per posture the input carries. An unknown set
// index wraps onto a recorded set and a short or mutated input decodes to
// zero-padded values, so no fuzzed input is a silent no-op.
func fuzzSeedTarget(f *testing.F, sets ...func(*fuzzSeedRegistrar)) {
	f.Helper()
	recorded := make([]fuzzSeedSet, len(sets))
	for i, register := range sets {
		rec := &fuzzSeedRegistrar{F: f}
		register(rec)
		if problem := fuzzSeedProblem(rec); problem != "" {
			f.Fatalf("fuzz seed set %s: %s", fuzzSeedFunctionName(register), problem)
		}
		recorded[i] = fuzzSeedSet{name: fuzzSeedFunctionName(register), seeds: rec.seeds, check: reflect.ValueOf(rec.check)}
		for start := 0; start < len(rec.seeds); start += fuzzSeedBundle {
			f.Add(uint16(i), fuzzSeedEncodeBundle(rec.seeds[start:min(start+fuzzSeedBundle, len(rec.seeds))]))
		}
	}
	f.Fuzz(func(t *testing.T, set uint16, raw []byte) {
		recorded[int(set)%len(recorded)].replay(t, raw)
	})
}

// fuzzSeedProblem returns why testing would reject the recorded set as a
// real fuzz target, or "" when it is acceptable: one fuzz function over
// *testing.T with fuzzable parameter types, at least one seed, and seeds
// whose value types equal the fuzz function's parameters.
func fuzzSeedProblem(rec *fuzzSeedRegistrar) string {
	fn := reflect.ValueOf(rec.check)
	if problem := fuzzSeedFuncProblem(fn); problem != "" {
		return problem
	}
	if len(rec.seeds) == 0 {
		return "no seed registered"
	}
	for _, args := range rec.seeds {
		if problem := fuzzSeedSeedProblem(fn.Type(), args); problem != "" {
			return problem
		}
	}
	return ""
}

// fuzzSeedFuncProblem reports an unusable recorded fuzz function.
func fuzzSeedFuncProblem(fn reflect.Value) string {
	if !fn.IsValid() || fn.Kind() != reflect.Func {
		return "no fuzz function registered"
	}
	signature := fn.Type()
	if signature.NumIn() < 2 || signature.In(0) != reflect.TypeFor[*testing.T]() {
		return "the fuzz function must take *testing.T and at least one fuzzed value"
	}
	for i := 1; i < signature.NumIn(); i++ {
		if _, ok := fuzzSeedCodecs[signature.In(i)]; !ok {
			return "unsupported type for fuzzing " + signature.In(i).String()
		}
	}
	return ""
}

// fuzzSeedSeedProblem reports a seed that does not fit the fuzz function's
// signature, or a nil byte string: decoding never yields nil, so a posture
// that must see an empty body gets an empty seed.
func fuzzSeedSeedProblem(signature reflect.Type, args []any) string {
	if len(args) != signature.NumIn()-1 {
		return "a seed does not have one value per fuzzed parameter"
	}
	for i, arg := range args {
		if reflect.TypeOf(arg) != signature.In(i+1) {
			return "a seed value's type differs from its fuzz function's parameter"
		}
		if value, ok := arg.([]byte); ok && value == nil {
			return "a byte-string seed must be empty, not nil"
		}
	}
	return ""
}

// replay runs the postures one input carries through the set's fuzz
// function, each inside a subtest named after the set and the posture's place
// in the entry: a failure names the contract that broke, and a posture's
// cleanups end with its own subtest rather than leaking into the next one. A
// recorded entry decodes to exactly its postures; a short or mutated input
// still runs a first posture and as many further ones as its bytes frame.
func (s fuzzSeedSet) replay(t *testing.T, raw []byte) {
	t.Helper()
	for place := 0; place < fuzzSeedBundle && (place == 0 || len(raw) > 0); place++ {
		values, rest := fuzzSeedDecodeValues(raw, s.seeds[0])
		t.Run(fmt.Sprintf("%s#%02d", s.name, place), func(t *testing.T) {
			args := make([]reflect.Value, 0, len(values)+1)
			args = append(args, reflect.ValueOf(t))
			for _, value := range values {
				args = append(args, reflect.ValueOf(value))
			}
			s.check.Call(args)
		})
		raw = rest
	}
}

// fuzzSeedDecodeValues reads one posture's arguments, typed like the set's
// first seed, from the front of raw and returns them with the remainder.
func fuzzSeedDecodeValues(raw []byte, templates []any) ([]any, []byte) {
	values := make([]any, 0, len(templates))
	for _, template := range templates {
		var value any
		raw, value = fuzzSeedDecode(raw, template)
		values = append(values, value)
	}
	return values, raw
}

// fuzzSeedCodec converts one fuzz argument between its Go value and bytes.
// A positive size is the fixed encoded width; zero marks a value of any
// length (byte strings and varints).
type fuzzSeedCodec struct {
	size   int
	decode func([]byte) any
	encode func(any) []byte
}

type fuzzSeedUnsigned interface {
	~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64
}

type fuzzSeedSigned interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}

func fuzzSeedUintCodec[U fuzzSeedUnsigned](width int) fuzzSeedCodec {
	return fuzzSeedCodec{size: width,
		decode: func(b []byte) any { return U(fuzzSeedUint64(b)) },
		encode: func(v any) []byte { return fuzzSeedAppend(nil, uint64(v.(U)), width) }}
}

// fuzzSeedIntCodec stores a signed value as a varint behind the codec's own
// length prefix, so no signedness conversion is needed on either side. A
// mutated input that is not a varint decodes to zero.
func fuzzSeedIntCodec[S fuzzSeedSigned]() fuzzSeedCodec {
	return fuzzSeedCodec{
		decode: func(b []byte) any {
			value, _ := binary.Varint(b)
			return S(value)
		},
		encode: func(v any) []byte { return binary.AppendVarint(nil, int64(v.(S))) }}
}

func fuzzSeedBoolEncode(v any) []byte {
	if v.(bool) {
		return []byte{1}
	}
	return []byte{0}
}

// fuzzSeedCodecs maps every type the fuzzing engine accepts to its codec.
var fuzzSeedCodecs = map[reflect.Type]fuzzSeedCodec{
	reflect.TypeFor[bool](): {size: 1,
		decode: func(b []byte) any { return b[0]&1 == 1 },
		encode: fuzzSeedBoolEncode},
	reflect.TypeFor[string](): {
		decode: func(b []byte) any { return string(b) },
		encode: func(v any) []byte { return []byte(v.(string)) }},
	// Like the engine's own generated inputs, a decoded byte string is never
	// nil, and it is a private copy: the engine reuses a []byte argument's
	// memory after the call.
	reflect.TypeFor[[]byte](): {
		decode: func(b []byte) any { return append(make([]byte, 0, len(b)), b...) },
		encode: func(v any) []byte { return v.([]byte) }},
	reflect.TypeFor[uint8]():  fuzzSeedUintCodec[uint8](1),
	reflect.TypeFor[uint16](): fuzzSeedUintCodec[uint16](2),
	reflect.TypeFor[uint32](): fuzzSeedUintCodec[uint32](4),
	reflect.TypeFor[uint64](): fuzzSeedUintCodec[uint64](8),
	reflect.TypeFor[uint]():   fuzzSeedUintCodec[uint](8),
	reflect.TypeFor[int8]():   fuzzSeedIntCodec[int8](),
	reflect.TypeFor[int16]():  fuzzSeedIntCodec[int16](),
	reflect.TypeFor[int32]():  fuzzSeedIntCodec[int32](),
	reflect.TypeFor[int64]():  fuzzSeedIntCodec[int64](),
	reflect.TypeFor[int]():    fuzzSeedIntCodec[int](),
	reflect.TypeFor[float32](): {size: 4,
		decode: func(b []byte) any { return math.Float32frombits(uint32(fuzzSeedUint64(b))) },
		encode: func(v any) []byte {
			return fuzzSeedAppend(nil, uint64(math.Float32bits(v.(float32))), 4)
		}},
	reflect.TypeFor[float64](): {size: 8,
		decode: func(b []byte) any { return math.Float64frombits(fuzzSeedUint64(b)) },
		encode: func(v any) []byte { return fuzzSeedAppend(nil, math.Float64bits(v.(float64)), 8) }},
}

// fuzzSeedEncode flattens one seed's arguments, in order: each value behind
// a 4-byte little-endian length.
func fuzzSeedEncode(args []any) []byte {
	var out []byte
	for _, arg := range args {
		value := fuzzSeedCodecs[reflect.TypeOf(arg)].encode(arg)
		out = fuzzSeedAppend(out, uint64(len(value)), 4)
		out = append(out, value...)
	}
	return out
}

// fuzzSeedEncodeBundle flattens the recorded postures of one corpus entry, in
// order: the encoding of each posture's arguments one after another.
func fuzzSeedEncodeBundle(postures [][]any) []byte {
	var out []byte
	for _, args := range postures {
		out = append(out, fuzzSeedEncode(args)...)
	}
	return out
}

// fuzzSeedDecode reads the next argument of raw as the type of template and
// returns the rest. A length the input cannot satisfy, or one that differs
// from a fixed width, truncates or zero-pads the value instead of failing.
func fuzzSeedDecode(raw []byte, template any) ([]byte, any) {
	codec := fuzzSeedCodecs[reflect.TypeOf(template)]
	head, rest := fuzzSeedTake(raw, 4)
	size := min(int(binary.LittleEndian.Uint32(head)), len(rest))
	value, tail := fuzzSeedTake(rest, size)
	if codec.size > 0 {
		value, _ = fuzzSeedTake(value, codec.size)
	}
	return tail, codec.decode(value)
}

// fuzzSeedUint64 reads a little-endian value of at most eight bytes.
func fuzzSeedUint64(b []byte) uint64 {
	var wide [8]byte
	copy(wide[:], b)
	return binary.LittleEndian.Uint64(wide[:])
}

// fuzzSeedAppend adds the width low-order little-endian bytes of value.
func fuzzSeedAppend(out []byte, value uint64, width int) []byte {
	return binary.LittleEndian.AppendUint64(out, value)[:len(out)+width]
}

// fuzzSeedTake splits raw into its first n bytes and the remainder; a short
// input is zero-padded.
func fuzzSeedTake(raw []byte, n int) ([]byte, []byte) {
	if len(raw) >= n {
		return raw[:n], raw[n:]
	}
	field := make([]byte, n)
	copy(field, raw)
	return field, nil
}

// fuzzSeedFunctionName is the bare name of a seed-set function; it names
// the subtest each of its replays runs under.
func fuzzSeedFunctionName(function any) string {
	path := runtime.FuncForPC(reflect.ValueOf(function).Pointer()).Name()
	_, name, _ := strings.Cut(path[strings.LastIndex(path, "/")+1:], ".")
	return name
}
