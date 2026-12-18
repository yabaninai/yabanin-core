//go:build unix

package packfile_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReadPinnedRejectsFIFOWithoutWriter(t *testing.T) {
	const (
		childRoot = "YABANIN_TEST_PACKFILE_FIFO_ROOT"
		name      = "pipe.json"
	)
	if dir := os.Getenv(childRoot); dir != "" {
		fixtures := openFixtureRoot(t, dir)
		info, err := fixtures.Lstat(name)
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeNamedPipe)
		requirePinnedRejection(t, fixtures, name, fixtureDigest(nil))
		root, err := packfile.OpenDirectory(filepath.Join(dir, name))
		require.Error(t, err)
		require.Nil(t, root)
		return
	}

	dir := t.TempDir()
	require.NoError(t, unix.Mkfifo(filepath.Join(dir, name), 0o600))
	binary, err := os.Executable()
	require.NoError(t, err)

	// A subprocess can be killed if opening the writerless FIFO blocks.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.v", "-test.run=^TestReadPinnedRejectsFIFOWithoutWriter$")
	cmd.Env = append(cmd.Environ(), childRoot+"="+dir)
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "writerless FIFO check did not finish: %s", output)
	require.NoError(t, err, "%s", output)
	require.Contains(t, string(output), "--- PASS: "+t.Name())
}
