package digitcheck

import (
	"encoding/json"
	"strings"
	"testing"
)

func twoCheckSteps() []Step {
	return []Step{
		{Weights: []int{7, 2, 4, 10, 3, 5, 9, 4, 6, 8}, Modulus: 11, Remainder: 10},
		{Weights: []int{3, 7, 2, 4, 10, 3, 5, 9, 4, 6, 8}, Modulus: 11, Remainder: 10},
	}
}

func mustCompile(t *testing.T, steps []Step) Check {
	t.Helper()
	check, err := Compile(steps)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return check
}

func TestMatchTwoChecks(t *testing.T) {
	var zero Check
	assertUnusable(t, zero)
	check := mustCompile(t, twoCheckSteps())
	for _, tc := range []struct {
		name, text string
		want       bool
	}{
		{"valid", "500100732259", true},
		{"first check wrong", "500100732269", false},
		{"empty", "", false},
		{"all zeroes", "000000000000", true},
		{"first check wrong, second consistent", "500100732266", false},
		{"second check wrong", "500100732258", false},
		{"both checks wrong", "500100732217", false},
		{"short", "50010073225", false},
		{"long", "5001007322590", false},
		{"non-digit in prefix", "50010x732259", false},
		{"non-digit in check", "50010073225:", false},
		{"Unicode digit at correct byte length", "000000000０", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := check.Match(tc.text); got != tc.want {
				t.Errorf("Match(%q) = %t, want %t", tc.text, got, tc.want)
			}
		})
	}
}

func TestMatchModuloOrder(t *testing.T) {
	check := mustCompile(t, []Step{
		{Weights: []int{0, 7}, Modulus: 13, Remainder: 5},
		{Weights: []int{1, 3, 8}, Modulus: 7, Remainder: 4},
	})
	// The sums 63 and 35 give 1 and 0. Reversing the operations would admit 0933.
	if !check.Match("0910") || check.Match("0933") || check.Match("0913") {
		t.Error("want only 0910 to match among 0910, 0933, and 0913")
	}
}

func TestMatchConfigurationBounds(t *testing.T) {
	if smallest := mustCompile(t, []Step{{Weights: []int{1}, Modulus: 2, Remainder: 2}}); !smallest.Match("31") || smallest.Match("30") {
		t.Error("minimum configuration must match 31 and reject 30")
	}
	weights := make([]int, 60)
	for i := range weights {
		weights[i] = 255
	}
	steps := []Step{{Weights: weights, Modulus: 65535, Remainder: 10}}
	for n := 61; n <= 63; n++ {
		steps = append(steps, Step{Weights: append(make([]int, n-1), 1), Modulus: 11, Remainder: 10})
	}
	// 137445 modulo 65535 leaves 6375. Each later step copies the preceding 5.
	largest := mustCompile(t, steps)
	if !largest.Match(strings.Repeat("9", 59)+"85555") || largest.Match(strings.Repeat("9", 59)+"85554") {
		t.Error("maximum configuration must require the final check digit")
	}
}

func TestCompileRejectsInvalidSteps(t *testing.T) {
	one := Step{Weights: []int{1}, Modulus: 2, Remainder: 2}
	two := Step{Weights: []int{0, 1}, Modulus: 2, Remainder: 2}
	three := Step{Weights: []int{0, 0, 1}, Modulus: 2, Remainder: 2}
	four := Step{Weights: []int{0, 0, 0, 1}, Modulus: 2, Remainder: 2}
	five := Step{Weights: []int{0, 0, 0, 0, 1}, Modulus: 2, Remainder: 2}
	for _, tc := range []struct {
		name  string
		steps []Step
	}{
		{"no checks", nil},
		{"five checks", []Step{one, two, three, four, five}},
		{"length 65", []Step{{Weights: append([]int{1}, make([]int, 63)...), Modulus: 2, Remainder: 2}}},
		{"missing prefix", []Step{{Modulus: 2, Remainder: 2}}},
		{"skipped length", []Step{one, three}},
		{"repeated length", []Step{one, one}},
		{"descending lengths", []Step{two, one}},
		{"zero weights after valid step", []Step{one, {Weights: []int{0, 0}, Modulus: 2, Remainder: 2}}},
		{"all weights zero", []Step{{Weights: []int{0, 0}, Modulus: 2, Remainder: 2}}},
		{"negative weight", []Step{{Weights: []int{1, -1}, Modulus: 2, Remainder: 2}}},
		{"weight 256", []Step{{Weights: []int{1, 256}, Modulus: 2, Remainder: 2}}},
		{"modulus 1", []Step{{Weights: []int{1}, Modulus: 1, Remainder: 2}}},
		{"modulus 65536", []Step{{Weights: []int{1}, Modulus: 65536, Remainder: 2}}},
		{"remainder 1", []Step{{Weights: []int{1}, Modulus: 2, Remainder: 1}}},
		{"remainder 11", []Step{{Weights: []int{1}, Modulus: 13, Remainder: 11}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, err := Compile(tc.steps)
			if err == nil {
				t.Error("Compile returned no error")
			}
			assertUnusable(t, check)
		})
	}
}

func assertUnusable(t *testing.T, check Check) {
	t.Helper()
	for n := 0; n <= 65; n++ {
		if check.Match(strings.Repeat("0", n)) {
			t.Errorf("unusable check matched %d zeroes", n)
		}
	}
}

func TestCompileIsolatesCallerSlices(t *testing.T) {
	steps := twoCheckSteps()
	check := mustCompile(t, steps)
	steps[0].Weights[0], steps[1].Weights[0] = 0, 0
	steps[1].Remainder = 2
	if !check.Match("500100732259") {
		t.Error("mutating caller weights and steps changed the check")
	}
}

func TestMatchDoesNotAllocate(t *testing.T) {
	check := mustCompile(t, twoCheckSteps())
	var matched, rejected bool
	if allocs := testing.AllocsPerRun(100, func() {
		matched, rejected = check.Match("500100732259"), !check.Match("500100732258")
	}); allocs != 0 || !matched || !rejected {
		t.Errorf("allocations per run = %g, matched = %t, rejected = %t; want 0, true, true", allocs, matched, rejected)
	}
}

func TestInventoryCheck(t *testing.T) {
	step := Step{Weights: []int{3, 1, 7, 9}, Modulus: 13, Remainder: 10}
	data, err := json.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"weights":[3,1,7,9],"modulus":13,"remainder":10}` {
		t.Fatalf("unexpected step encoding: %s", data)
	}
	check := mustCompile(t, []Step{step})
	// For 1234 the weighted sum is 62, leaving 10 modulo 13.
	if !check.Match("12340") || check.Match("12341") || check.Match("92340") {
		t.Fatal("inventory control requires the original prefix and check digit")
	}
}

func TestMatchChecksZeroWeightPositions(t *testing.T) {
	check := mustCompile(t, []Step{{Weights: []int{1, 0, 0, 0}, Modulus: 11, Remainder: 10}})
	if !check.Match("10001") {
		t.Fatal("expected a valid ASCII prefix")
	}
	for _, text := range []string{"1９1", "1X001", "1/001", "1\xff001"} {
		if check.Match(text) {
			t.Errorf("accepted non-digit at a zero-weight position in %q", text)
		}
	}
}
