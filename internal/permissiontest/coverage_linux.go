package permissiontest

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func coverageDirectories(t *testing.T, fixture string) (child, parent string) {
	t.Helper()
	if testing.CoverMode() == "" {
		return "", ""
	}
	parent = flag.Lookup("test.gocoverdir").Value.String()
	if parent == "" {
		t.Fatal("coverage for permission tests requires the intermediate directory supplied by go test")
	}
	child = filepath.Join(fixture, "coverage")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(child, uid, uid); err != nil {
		t.Fatal(err)
	}
	return child, parent
}

var counterName = regexp.MustCompile(`^covcounters\.[a-f0-9]{32}\.[0-9]+\.[0-9]+$`)

func collectCounters(t *testing.T, child, parent string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(child, "covcounters.*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one child coverage counter file, got %v: %v", files, err)
	}
	name := filepath.Base(files[0])
	if !counterName.MatchString(name) {
		t.Fatalf("unexpected child coverage counter name %q", name)
	}
	root, err := os.OpenRoot(child)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	// The identical parent binary emits the matching metadata and Go merges the counters at teardown.
	if err := os.WriteFile(filepath.Join(parent, name), data, 0o600); err != nil { // #nosec G703 -- Go test supplies the parent directory; counterName allows only a single validated basename.
		t.Fatal(err)
	}
}
