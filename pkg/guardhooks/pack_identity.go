package guardhooks

import (
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidDurablePackID reports whether a directory ID can be restored from a
// comma-separated list of id@version pairs. Built-in detectors have no entry.
func ValidDurablePackID(id string) bool {
	return filepath.IsLocal(id) && filepath.Base(id) == id && id != "." &&
		id != "core.guardrails" && utf8.ValidString(id) &&
		!strings.ContainsAny(id, "@,\x00") && strings.TrimLeftFunc(id, unicode.IsSpace) == id
}

// ValidDurablePackVersion allows '@' and leading spaces after the first '@'.
// Older readers trim the outer edges of each pair.
func ValidDurablePackVersion(version string) bool {
	return version != "" && utf8.ValidString(version) &&
		!strings.ContainsAny(version, ",\x00") && strings.TrimRightFunc(version, unicode.IsSpace) == version
}
