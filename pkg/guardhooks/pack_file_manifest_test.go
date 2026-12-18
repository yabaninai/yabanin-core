package guardhooks

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadPackManifestExactBytes(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "manifest.json")
	sample := []byte("  {\"pack_id\": \"alpha\"}\r\n")
	for _, content := range [][]byte{sample, bytes.Repeat([]byte{'x'}, MaxPackManifestBytes)} {
		require.NoError(t, os.WriteFile(path, content, 0o600))
		got, err := ReadPackManifest(root)
		require.NoError(t, err)
		require.Equal(t, content, got)
	}
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{'x'}, MaxPackManifestBytes+1), 0o600))
	got, err := ReadPackManifest(root)
	require.ErrorIs(t, err, ErrPackManifestTooLarge)
	require.ErrorContains(t, err, "byte limit")
	require.Nil(t, got)
}

func TestReadPackManifestMissingOrInvalid(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{root, filepath.Join(root, "missing")} {
		data, err := ReadPackManifest(dir)
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.Nil(t, data)
	}
	data, err := ReadPackManifest("")
	require.ErrorIs(t, err, fs.ErrInvalid)
	require.Nil(t, data)

	require.NoError(t, os.Mkdir(filepath.Join(root, "manifest.json"), 0o700))
	data, err = ReadPackManifest(root)
	require.Error(t, err)
	require.Nil(t, data)
}
