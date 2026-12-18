package guardhooks

import (
	"errors"
	"strings"
	"testing"
)

func loadWeightedDirectRedactHook(t *testing.T, mode Mode) *Hook {
	t.Helper()
	root, manifest := writeWeightedPack(t, weightedPackSchema, weightedPackJSON)
	h, err := LoadPackHook(mode, []PackSource{{Root: root, Manifest: manifest}})
	if err != nil {
		t.Fatalf("LoadPackHook(%q): %v", mode, err)
	}
	return h
}

func TestWeightedPackDirectRedactMatches(t *testing.T) {
	h := loadWeightedDirectRedactHook(t, ModeRedact)
	for _, tc := range []struct{ name, input, want string }{
		{"valid", "id 12340", "id [REDACTED_SECRET]"},
		{"JSON string", `{"id":"12340"}`, `{"id":"[REDACTED_SECRET]"}`},
		{"below scan threshold", "user@example.com 12341", "[REDACTED_EMAIL] 12341"},
		{"checksum decoy", "12341", "12341"},
		{"word boundary decoys", "x12340 / 12340x / _12340 / 12340_", "x12340 / 12340x / _12340 / 12340_"},
		{"mixed UTF-8", "Ω 12340 / 🧪 12341 / 26240 界", "Ω [REDACTED_SECRET] / 🧪 12341 / [REDACTED_SECRET] 界"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.Redact(tc.input); got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestWeightedPackDirectRedactCandidateBudget(t *testing.T) {
	h := loadWeightedDirectRedactHook(t, ModeRedact)
	const decoy = "12341;"
	tail := strings.Repeat(decoy, 9_999)
	if got, want := h.Redact("12340;"+tail), "[REDACTED_SECRET];"+tail; got != want {
		t.Error("Redact at 10,000 candidates: want only the first candidate redacted")
	}
	if got := h.Redact("12340;" + tail + decoy); got != "" {
		t.Errorf("Redact at 10,001 candidates returned %d bytes, want 0", len(got))
	}
}

func TestWeightedPackDirectRedactNonredactingModes(t *testing.T) {
	const input = "Ω 12340 / 12341 界"
	for _, mode := range []Mode{ModeOff, ModeLog, ModeDeny} {
		t.Run(string(mode), func(t *testing.T) {
			h := loadWeightedDirectRedactHook(t, mode)
			if got := h.Redact(input); got != input {
				t.Errorf("Redact(%q) = %q, want unchanged input", input, got)
			}
		})
	}
}

func TestWeightedPackDirectRedactUnsafeJSON(t *testing.T) {
	h := loadWeightedDirectRedactHook(t, ModeRedact)
	for _, text := range []string{"12340", `{"id":12340}`} {
		if out, _, err := h.Apply(text); !errors.Is(err, ErrDenied) || out != nil {
			t.Fatalf("Apply returned %d bytes, err=%v", len(out), err)
		}
		if got := h.Redact(text); got != "" {
			t.Errorf("Redact returned %d bytes for unsafe JSON", len(got))
		}
	}
}

func TestWeightedPackDirectRedactSinglePass(t *testing.T) {
	dir := t.TempDir()
	const spec = `{"detectors":[{"rule_id":"label","rule_version":"1","category":"email","pattern":"REDACTED_SECRET"}]}`
	legacy := PackSource{Root: dir, Manifest: p8finPack(t, dir, []byte(spec), "example.v1", "1")}
	v1, err := LoadPackHook(ModeRedact, []PackSource{legacy})
	if err != nil {
		t.Fatal(err)
	}
	const input = "REDACTED_SECRET / 12340"
	if got := v1.Redact(input); got != input {
		t.Fatalf("v1 standalone redaction changed: %q", got)
	}

	root, manifest := writeWeightedPack(t, weightedPackSchema, weightedPackJSON)
	mixed, err := LoadPackHook(ModeRedact, []PackSource{legacy, {Root: root, Manifest: manifest}})
	if err != nil {
		t.Fatal(err)
	}
	const want = "[REDACTED_EMAIL] / [REDACTED_SECRET]"
	if out, _, err := mixed.Apply(input); err != nil || string(out) != want {
		t.Fatalf("Apply = %q, err=%v, want %q", out, err, want)
	}
	if got := mixed.Redact(input); got != want {
		t.Fatalf("Redact = %q, want %q", got, want)
	}
}
