//go:build unix

package packfile_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReadPinnedRejectsFIFOWithoutWriter(t *testing.T) {
	const name = "pipe.json"
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	require.NoError(t, unix.Mkfifo(path, 0o600))
	fixtures := openFixtureRoot(t, dir)
	info, err := fixtures.Lstat(name)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeNamedPipe)

	digest := fixtureDigest(nil)
	requireFIFORefusal(t, path, func() ([]byte, error) {
		return packfile.ReadPinned(fixtures, name, digest)
	})
	requireFIFORefusal(t, path, func() (*os.Root, error) {
		return packfile.OpenDirectory(path)
	})
}

func requireFIFORefusal[T any](t *testing.T, path string, attempt func() (T, error)) {
	t.Helper()
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := attempt()
		done <- result{value, err}
	}()
	select {
	case got := <-done:
		require.Error(t, got.err)
		require.Nil(t, got.value)
	case <-time.After(2 * time.Second):
		// Only a failing reader gets a writer. Close it immediately to deliver EOF.
		if fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = unix.Close(fd)
		}
		t.Fatal("opening a FIFO without a writer blocked")
	}
}
