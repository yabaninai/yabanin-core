package packfile_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/stretchr/testify/require"
)

func TestReadRegularReturnsExactBytesAndRejectsUnsafeNames(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "root")
	require.NoError(t, os.Mkdir(dir, 0o700))
	data := []byte("sample-token\n")
	writeFixture(t, filepath.Join(dir, "credential"), data)
	writeFixture(t, filepath.Join(parent, "outside"), data)
	require.NoError(t, os.Symlink(filepath.Join("..", "outside"), filepath.Join(dir, "link")))
	root := openFixtureRoot(t, dir)

	got, err := packfile.ReadRegular(root, "credential")
	require.NoError(t, err)
	require.Equal(t, data, got, "an unpinned read returns the file's exact bytes")
	for name, label := range map[string]string{
		"link": "symlink", "missing": "absent", "": "empty", "../outside": "traversal",
		"nested/credential": "path", ".hidden": "leading_dot",
	} {
		t.Run(label, func(t *testing.T) {
			got, err := packfile.ReadRegular(root, name)
			require.Error(t, err)
			require.Nil(t, got, "a rejected name returns no bytes")
		})
	}
	got, err = packfile.ReadRegular(nil, "credential")
	require.Error(t, err)
	require.Nil(t, got)
}
