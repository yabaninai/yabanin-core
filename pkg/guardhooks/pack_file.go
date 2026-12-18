package guardhooks

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func openPackRoot(path string) (*os.Root, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(abs)
}

func resolvePackFile(root *os.Root, name, label string) (string, error) {
	local := filepath.FromSlash(name)
	if _, err := root.Stat(local); err == nil {
		return local, nil
	}

	// os.Root rejects absolute symlinks. Resolve those only while the name
	// still denotes this directory, and always open through the same handle.
	base, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	realPath, err := filepath.EvalSymlinks(filepath.Join(base, local))
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	rel, err := filepath.Rel(base, realPath)
	if err != nil || !filepath.IsLocal(rel) || !samePackRoot(root, base) {
		return "", fmt.Errorf("%s escapes pack root", label)
	}
	return rel, nil
}

func samePackRoot(root *os.Root, base string) bool {
	pinned, pinnedErr := root.Stat(".")
	current, currentErr := os.Stat(base)
	return pinnedErr == nil && currentErr == nil && os.SameFile(pinned, current)
}

func readPackFile(root *os.Root, name, scope, label string) ([]byte, error) {
	handle, err := openPackFile(root, name)
	if err != nil {
		return nil, fmt.Errorf("%s: read %s: %w", scope, label, err)
	}
	data, readErr := readRegularPackFile(handle)
	closeErr := handle.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%s: read %s: %w", scope, label, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%s: close %s: %w", scope, label, closeErr)
	}
	return data, nil
}

func readRegularPackFile(handle *os.File) ([]byte, error) {
	if err := requireRegularPackFile(handle.Stat()); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(handle, MaxDetectorFileBytes+1))
}

func requireRegularPackFile(info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return nil
}
