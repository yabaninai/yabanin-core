package packfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// ValidDirectory preserves native resolution of symlinks followed by "..".
func ValidDirectory(dir string) bool {
	return filepath.IsAbs(dir) && strings.TrimSpace(dir) == dir && !strings.ContainsFunc(dir, unicode.IsControl)
}

// OpenDirectory requires a directory even on systems where opening a FIFO
// would otherwise block until a writer connects.
func OpenDirectory(dir string) (*os.Root, error) {
	if !ValidDirectory(dir) {
		return nil, errors.New("packfile: expected an absolute directory")
	}
	if !os.IsPathSeparator(dir[len(dir)-1]) {
		dir += string(os.PathSeparator)
	}
	return os.OpenRoot(dir)
}
