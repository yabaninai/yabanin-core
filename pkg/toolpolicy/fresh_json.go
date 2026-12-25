package toolpolicy

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"strconv"
	"strings"
)

func decodeFreshArgs(args []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var value any
	// The strict jsontext validity check subsumes every v1 decode failure:
	// the v1 scanner rejects only broken syntax and nesting beyond the same
	// 10,000-level depth cap, both of which jsontext rejects as well. One
	// gate therefore covers both decoders and carries one failure message.
	if err := dec.Decode(&value); err != nil || !jsontext.Value(args).IsValid() {
		return nil, errors.New("toolpolicy: invalid or ambiguous call arguments")
	}
	if !boundedArgumentNumbers(value) {
		return nil, errors.New("toolpolicy: call argument number exceeds exact evaluation limits")
	}
	return value, nil
}

func boundedArgumentNumbers(value any) bool {
	switch v := value.(type) {
	case json.Number:
		return boundedArgumentNumber(v.String())
	case []any:
		for _, item := range v {
			if !boundedArgumentNumbers(item) {
				return false
			}
		}
	case map[string]any:
		for _, item := range v {
			if !boundedArgumentNumbers(item) {
				return false
			}
		}
	}
	return true
}

// Bound the exact-rational work done by the schema evaluator.
const maxArgumentNumber = 1024

func boundedArgumentNumber(s string) bool {
	if len(s) > maxArgumentNumber {
		return false
	}
	i := strings.IndexAny(s, "eE")
	if i < 0 {
		return true
	}
	exponent, err := strconv.Atoi(s[i+1:])
	return err == nil && exponent >= -maxArgumentNumber && exponent <= maxArgumentNumber
}
