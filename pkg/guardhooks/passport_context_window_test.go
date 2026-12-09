package guardhooks

import (
	"strings"
	"testing"
)

func TestPassportContextWindowBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		want         bool
	}{
		{"exactly 60 runes", "ПАСПОРТ" + strings.Repeat("я", 53), true},
		{"61 runes", "ПАСПОРТ" + strings.Repeat("я", 54), false},
		{"english case", "Passport ", true},
		{"missing context", strings.Repeat("x", 1000), false},
		{"invalid bytes retained as replacement", "passport" + strings.Repeat("\xff", 52), true},
		{"invalid bytes outside window", "passport" + strings.Repeat("\xff", 53), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := passportContext(tc.prefix, len(tc.prefix)); got != tc.want {
				t.Errorf("passportContext = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPassportDenseCandidatesRetainFindings(t *testing.T) {
	text := "паспорт " + strings.Repeat("1234567890 ", 8)
	got := detectPassport(text)
	if len(got) != 5 {
		t.Fatalf("got %d findings, want 5: %+v", len(got), got)
	}
	for i, f := range got {
		if f.Start != len("паспорт ")+i*11 || f.End != len("паспорт ")+i*11+10 || f.Confidence != 0.9 {
			t.Errorf("finding %d: %+v", i, f)
		}
	}
}

func BenchmarkPassportContextLongPrefix(b *testing.B) {
	text := strings.Repeat("x", 1<<20) + "passport "
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !passportContext(text, len(text)) {
			b.Fatal("lost context")
		}
	}
}
