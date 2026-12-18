package guardhooks

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func resolvePackFile(rootReal, name, label string) (string, error) {
	// Preserve absolute in-pack links; the subsequent root-relative open enforces confinement.
	realPath, err := filepath.EvalSymlinks(filepath.Join(rootReal, filepath.FromSlash(name)))
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	rel, err := filepath.Rel(rootReal, realPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s escapes pack root", label)
	}
	return rel, nil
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
