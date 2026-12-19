//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package guardhooks

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPackReadsRejectDetectorFIFO(t *testing.T) {
	t.Run("VerifyPack", func(t *testing.T) { checkDetectorFIFO(t, VerifyPack) })
	t.Run("loadVerifiedDetectorFile", func(t *testing.T) { checkDetectorFIFO(t, loadVerifiedDetectorFile) })
}

func checkDetectorFIFO[T any](t *testing.T, read func(string, PackManifest) (T, error)) {
	t.Helper()
	_, data := writeLifecyclePack(t)
	manifest, err := DecodePackManifest(data)
	if err != nil {
		t.Fatal(err)
	}
	manifest.Files[0].SHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	root := t.TempDir()
	path := filepath.Join(root, "detector.json")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := read(root, manifest)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected non-regular detector.json rejection, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("detector.json FIFO blocked without a peer (worker exited after cleanup: %t)", unblockDetectorFIFO(path, done))
	}
}

func unblockDetectorFIFO(path string, done <-chan error) bool {
	// Pair with a blocked open, then deliver EOF to match the empty digest.
	for range 100 {
		if fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
			_ = unix.Close(fd)
		}
		select {
		case _, received := <-done:
			return received
		case <-time.After(10 * time.Millisecond):
		}
	}
	return false
}
