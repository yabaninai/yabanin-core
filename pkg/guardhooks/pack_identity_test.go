package guardhooks

import (
	"path/filepath"
	"testing"
)

func TestValidDurablePackID(t *testing.T) {
	for _, id := range []string{"example.marker", "core", "legacy ", "two words", "商品"} {
		if !ValidDurablePackID(id) {
			t.Errorf("rejected representable pack ID %q", id)
		}
	}
	for _, id := range []string{
		"", ".", "..", string(filepath.Separator), "dir/child", "core.guardrails",
		"a@b", "a,b", "a\x00b", "a\xffb", " leading", "\u00a0leading",
	} {
		if ValidDurablePackID(id) {
			t.Errorf("accepted invalid pack ID %q", id)
		}
	}
}

func TestValidDurablePackVersion(t *testing.T) {
	for _, version := range []string{"1.2.3", "1@next", " 1", "release 2", "@", "v1/preview"} {
		if !ValidDurablePackVersion(version) {
			t.Errorf("rejected representable pack version %q", version)
		}
	}
	for _, version := range []string{"", " ", "1,2", "1\x00", "1\xff", "1 ", "1\u00a0"} {
		if ValidDurablePackVersion(version) {
			t.Errorf("accepted invalid pack version %q", version)
		}
	}
}
