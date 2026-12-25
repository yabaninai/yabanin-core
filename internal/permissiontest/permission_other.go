//go:build !linux

package permissiontest

import "testing"

func checkChild(*testing.T, func(string)) bool { return false }

func runRoot(t *testing.T, _ func(string)) {
	t.Helper()
	t.Skip("dropping root credentials for filesystem permission tests requires Linux")
}
