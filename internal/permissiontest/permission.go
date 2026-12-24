// Package permissiontest re-executes filesystem permission tests as a non-root user.
package permissiontest

import (
	"os"
	"testing"
)

// Run prepares the fixture as the test runner and checks it without root privileges.
// The check must return normally to prove it ran without skipping.
func Run(t *testing.T, prepare, check func(string)) {
	t.Helper()
	if checkChild(t, check) {
		return
	}
	if os.Geteuid() != 0 {
		dir := t.TempDir()
		prepare(dir)
		check(dir)
		return
	}
	runRoot(t, prepare)
}
