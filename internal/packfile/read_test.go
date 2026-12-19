package packfile_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/stretchr/testify/require"
)

const assetLimit = 65_536

func TestReadPinnedReturnsExactBytes(t *testing.T) {
	const suffix = "_A-0.part.json"
	for _, tc := range []struct {
		label string
		name  string
		data  []byte
	}{
		{"minimum", "0.json", []byte{0xff}},
		{"maximum", strings.Repeat("Z", 128-len(suffix)) + suffix, bytes.Repeat([]byte{0, '\r', '\n', 0xff}, assetLimit/4)},
	} {
		t.Run(tc.label, func(t *testing.T) {
			dir := t.TempDir()
			writeFixture(t, filepath.Join(dir, tc.name), tc.data)
			root := openFixtureRoot(t, dir)

			got, err := packfile.ReadPinned(root, tc.name, fixtureDigest(tc.data))
			require.NoError(t, err)
			require.True(t, bytes.Equal(tc.data, got), "returned bytes differ from the fixture")
		})
	}
}

func TestReadPinnedRejectsInvalidBasenames(t *testing.T) {
	data := []byte("pack contents")
	for _, tc := range []struct {
		label string
		name  string
	}{
		{"extension_only", ".json"},
		{"leading_dot", ".asset.json"},
		{"leading_dash", "-asset.json"},
		{"leading_underscore", "_asset.json"},
		{"consecutive_dots", "asset..v1.json"},
		{"non_ascii_start", "éasset.json"},
		{"non_ascii_body", "assét.json"},
		{"space", "asset name.json"},
		{"punctuation", "asset+.json"},
		{"uppercase_extension", "asset.JSON"},
		{"missing_extension", "asset"},
		{"extra_extension", "asset.json.bak"},
		{"overlong", strings.Repeat("a", 124) + ".json"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			dir := t.TempDir()
			writeFixture(t, filepath.Join(dir, tc.name), data)
			requirePinnedRejection(t, openFixtureRoot(t, dir), tc.name, fixtureDigest(data))
		})
	}
}

func TestReadPinnedRejectsNonBasenamePaths(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "root")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested"), 0o700))
	data := []byte("same pinned bytes at every path")
	writeFixture(t, filepath.Join(parent, "asset.json"), data)
	writeFixture(t, filepath.Join(dir, "asset.json"), data)
	writeFixture(t, filepath.Join(dir, "nested", "asset.json"), data)
	if filepath.Separator != '\\' {
		writeFixture(t, filepath.Join(dir, `nested\asset.json`), data)
	}
	root := openFixtureRoot(t, dir)
	digest := fixtureDigest(data)
	for _, tc := range []struct {
		label string
		name  string
	}{
		{"empty", ""},
		{"nul", "asset\x00.json"},
		{"absolute", filepath.Join(dir, "asset.json")},
		{"nested", "nested/asset.json"},
		{"backslash", `nested\asset.json`},
		{"dot_component", "./asset.json"},
		{"inside_traversal", "nested/../asset.json"},
		{"outside_traversal", "../asset.json"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			requirePinnedRejection(t, root, tc.name, digest)
		})
	}
}

func TestReadPinnedRejectsInvalidDigests(t *testing.T) {
	dir := t.TempDir()
	const name = "asset.json"
	data := []byte("abc")
	writeFixture(t, filepath.Join(dir, name), data)
	root := openFixtureRoot(t, dir)
	digest := fixtureDigest(data)

	for _, tc := range []struct {
		label  string
		digest string
	}{
		{"empty", ""},
		{"short", digest[:63]},
		{"long", digest + "0"},
		{"uppercase", strings.ToUpper(digest)},
		{"mixed_case", strings.ToUpper(digest[:1]) + digest[1:]},
		{"non_hex", "g" + digest[1:]},
		{"prefixed", "sha256:" + digest},
		{"whitespace", digest + "\n"},
		{"wrong_pin", fixtureDigest([]byte("abd"))},
	} {
		t.Run(tc.label, func(t *testing.T) {
			requirePinnedRejection(t, root, name, tc.digest)
		})
	}
}

func TestReadPinnedRejectsInvalidSizes(t *testing.T) {
	dir := t.TempDir()
	large := bytes.Repeat([]byte{0xff}, assetLimit+1)
	writeFixture(t, filepath.Join(dir, "empty.json"), nil)
	writeFixture(t, filepath.Join(dir, "large.json"), large)
	root := openFixtureRoot(t, dir)

	t.Run("empty", func(t *testing.T) {
		requirePinnedRejection(t, root, "empty.json", fixtureDigest(nil))
	})
	t.Run("one_over_limit", func(t *testing.T) {
		requirePinnedRejection(t, root, "large.json", fixtureDigest(large))
	})
	t.Run("oversized_with_matching_prefix", func(t *testing.T) {
		requirePinnedRejection(t, root, "large.json", fixtureDigest(large[:assetLimit]))
	})
}

func TestReadPinnedRejectsNilRoot(t *testing.T) {
	requirePinnedRejection(t, nil, "asset.json", fixtureDigest([]byte("pack contents")))
}

func TestReadPinnedRejectsDirectoryAndMissingFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "directory.json"), 0o700))
	root := openFixtureRoot(t, dir)
	for _, name := range []string{"directory.json", "missing.json"} {
		t.Run(name, func(t *testing.T) {
			requirePinnedRejection(t, root, name, fixtureDigest(nil))
		})
	}
}

func TestReadPinnedRejectsSymlinksWithMatchingContent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "root")
	require.NoError(t, os.Mkdir(dir, 0o700))
	data := []byte("symlink target contents")
	writeFixture(t, filepath.Join(dir, "inside.json"), data)
	writeFixture(t, filepath.Join(parent, "outside.json"), data)
	root := openFixtureRoot(t, dir)

	for _, tc := range []struct {
		label  string
		target string
	}{
		{"inside", "inside.json"},
		{"outside", filepath.Join("..", "outside.json")},
	} {
		t.Run(tc.label, func(t *testing.T) {
			name := tc.label + "-link.json"
			require.NoError(t, os.Symlink(tc.target, filepath.Join(dir, name)))
			requirePinnedRejection(t, root, name, fixtureDigest(data))
		})
	}
}

func TestReadPinnedStaysWithRootAfterParentRename(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "original")
	dir := filepath.Join(parent, "assets")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	const name = "asset.json"
	original := []byte("original bytes")
	replacement := []byte("different bytes at the old path")
	writeFixture(t, filepath.Join(dir, name), original)
	root := openFixtureRoot(t, dir)

	require.NoError(t, os.Rename(parent, filepath.Join(base, "moved")))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	writeFixture(t, filepath.Join(dir, name), replacement)

	got, err := packfile.ReadPinned(root, name, fixtureDigest(original))
	require.NoError(t, err)
	require.Equal(t, original, got)
	requirePinnedRejection(t, root, name, fixtureDigest(replacement))
}

func TestReadPinnedRejectsChangedBytesAtSameName(t *testing.T) {
	dir := t.TempDir()
	const name = "asset.json"
	path := filepath.Join(dir, name)
	original := []byte("first")
	writeFixture(t, path, original)
	root := openFixtureRoot(t, dir)
	digest := fixtureDigest(original)

	got, err := packfile.ReadPinned(root, name, digest)
	require.NoError(t, err)
	require.Equal(t, original, got)
	writeFixture(t, path, []byte("other"))
	got, err = packfile.ReadPinned(root, name, digest)
	require.ErrorIs(t, err, packfile.ErrDigestMismatch)
	require.Nil(t, got)
}

func fixtureDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func openFixtureRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, root.Close())
	})
	return root
}

func requirePinnedRejection(t *testing.T, root *os.Root, name, digest string) {
	t.Helper()
	got, err := packfile.ReadPinned(root, name, digest)
	require.Error(t, err)
	require.Nil(t, got, "failure must not return file bytes")
}
