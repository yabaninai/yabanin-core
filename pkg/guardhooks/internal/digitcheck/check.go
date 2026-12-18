// Package digitcheck validates consecutive trailing check digits of ASCII strings.
package digitcheck

import (
	"errors"
	"fmt"
	"slices"
)

const (
	maxSteps  = 4
	maxDigits = 64
)

// Step checks the digit at len(Weights) against the weighted prefix sum
// reduced first modulo Modulus, then modulo Remainder.
type Step struct {
	Weights   []int `json:"weights"`
	Modulus   int   `json:"modulus"`
	Remainder int   `json:"remainder"`
}

// Check is safe for concurrent use. Its zero value never matches.
type Check struct {
	steps []Step
	width int
}

// Compile validates the whole sequence and takes a private copy of the weights.
func Compile(steps []Step) (Check, error) {
	if len(steps) == 0 || len(steps) > maxSteps {
		return Check{}, fmt.Errorf("digit check requires 1 to %d steps", maxSteps)
	}
	first := len(steps[0].Weights)
	if first == 0 || first > maxDigits-len(steps) {
		return Check{}, fmt.Errorf("digit check requires a nonempty prefix and at most %d digits", maxDigits)
	}

	compiled := make([]Step, len(steps))
	for i, step := range steps {
		if err := step.validate(first + i); err != nil {
			return Check{}, fmt.Errorf("digit check step %d: %w", i+1, err)
		}
		step.Weights = slices.Clone(step.Weights)
		compiled[i] = step
	}
	return Check{steps: compiled, width: first + len(steps)}, nil
}

func (s Step) validate(prefix int) error {
	if len(s.Weights) != prefix {
		return fmt.Errorf("expected %d weights for the preceding digits", prefix)
	}
	if s.Modulus < 2 || s.Modulus > 65535 {
		return errors.New("modulus must be between 2 and 65535")
	}
	if s.Remainder < 2 || s.Remainder > 10 {
		return errors.New("remainder must be between 2 and 10")
	}
	total := 0
	for _, weight := range s.Weights {
		if weight < 0 || weight > 255 {
			return errors.New("weight must be between 0 and 255")
		}
		total += weight
	}
	if total == 0 {
		return errors.New("at least one weight must be nonzero")
	}
	return nil
}

// Match checks the entire string. Each subsequent step includes the earlier check digits.
func (c Check) Match(text string) bool {
	if c.width == 0 || len(text) != c.width {
		return false
	}
	for i := range len(text) {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	for _, step := range c.steps {
		sum := 0
		for i, weight := range step.Weights {
			sum += int(text[i]-'0') * weight
		}
		if sum%step.Modulus%step.Remainder != int(text[len(step.Weights)]-'0') {
			return false
		}
	}
	return true
}
