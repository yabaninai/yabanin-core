package permissiontest

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	uid       = 65534
	childCase = "YABANIN_PERMISSION_TEST_CASE"
	childDir  = "YABANIN_PERMISSION_TEST_DIR"
	checked   = "filesystem permission assertions completed"
)

func runRoot(t *testing.T, prepare func(string)) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "yabanin-permission-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	prepare(dir)
	// The test executable may be below a private Go build directory.
	exe := filepath.Join(dir, "permission.test")
	data, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatal(err)
	}
	runChild(t, exe, dir)
}

func runChild(t *testing.T, exe, dir string) {
	t.Helper()
	parts := strings.Split(t.Name(), "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run="+strings.Join(parts, "/"))
	cmd.Env = append(os.Environ(), childCase+"="+t.Name(), childDir+"="+dir)
	// Leaving NoSetGroups false clears inherited supplementary groups.
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(append([]byte("\n"), out...), []byte("\n"+checked+"\n")) {
		t.Fatalf("permission test child did not complete: %v\n%s", err, out)
	}
}

func checkChild(t *testing.T, check func(string)) bool {
	t.Helper()
	if os.Getenv(childCase) != t.Name() {
		return false
	}
	groups, err := os.Getgroups()
	if err != nil || os.Geteuid() != uid || os.Getegid() != uid || len(groups) != 0 {
		t.Fatalf("wrong permission test child credentials: uid=%d gid=%d groups=%v: %v", os.Geteuid(), os.Getegid(), groups, err)
	}
	check(os.Getenv(childDir))
	fmt.Println(checked)
	return true
}
