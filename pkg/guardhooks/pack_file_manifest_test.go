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

func TestLoadDetectorPackPreviewPolicy(t *testing.T) {
	signer := newSigningFixture(t)
	verifier := testVerifier(t, signer)
	dir, signed := writeSignedPack(t, signer, "example.pack", "1", testSignKeyID)
	path := filepath.Join(dir, "local.pack")
	padded := append(signed, bytes.Repeat([]byte{' '}, MaxPackManifestBytes-len(signed))...)
	require.NoError(t, os.WriteFile(path, padded, 0o600))
	pack, detectors, err := LoadDetectorPackPreview(path, verifier)
	require.NoError(t, err)
	require.Equal(t, "example.pack", pack.Manifest.PackID)
	require.Len(t, detectors, 1)
	require.Equal(t, "signed-rule", detectors[0].Identity().RuleID)

	require.NoError(t, os.WriteFile(path, append(padded, ' '), 0o600))
	_, detectors, err = LoadDetectorPackPreview(path, verifier)
	require.ErrorIs(t, err, ErrPackManifestTooLarge)
	require.Nil(t, detectors)

	unsigned, err := canonicalPackPayload(pack.Manifest)
	require.NoError(t, err)
	_, _, err = LoadDetectorPackWithVerifier(dir, unsigned, verifier)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, unsigned, 0o600))
	_, detectors, err = LoadDetectorPackPreview(path, nil)
	require.NoError(t, err)
	require.Len(t, detectors, 1)
	require.NoError(t, os.Remove(filepath.Join(dir, "detector.json")))
	_, detectors, err = LoadDetectorPackPreview(path, verifier)
	require.ErrorContains(t, err, "signature required")
	require.Nil(t, detectors)
}
