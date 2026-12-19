//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package guardhooks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReadPackManifestRejectsFIFO(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "manifest.json")
	require.NoError(t, unix.Mkfifo(path, 0o600))
	done := make(chan error, 1)
	go func() {
		data, err := ReadPackManifest(root)
		if data != nil {
			err = errors.New("received data from a FIFO")
		}
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "not a regular file")
	case <-time.After(time.Second):
		t.Fatalf("manifest.json FIFO blocked without a peer (worker exited after cleanup: %t)", unblockDetectorFIFO(path, done))
	}
}

func TestReadPackManifestConfinesLinks(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "manifest.json")
	content := []byte("linked manifest")
	inside := filepath.Join(root, "payload")
	require.NoError(t, os.WriteFile(inside, content, 0o600))
	require.NoError(t, os.Symlink(inside, path))
	got, err := ReadPackManifest(root)
	require.NoError(t, err)
	require.Equal(t, content, got)

	outside := filepath.Join(t.TempDir(), "payload")
	require.NoError(t, os.WriteFile(outside, content, 0o600))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(outside, path))
	got, err = ReadPackManifest(root)
	require.ErrorContains(t, err, "escapes pack root")
	require.Nil(t, got)
}
