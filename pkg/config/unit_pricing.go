package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// maxUnitPricingFile bounds the unit price snapshot read at startup.
const maxUnitPricingFile = 1 << 20

// UnitPricingFile is YABANIN_UNIT_PRICING_FILE: an absolute regular file, at
// most 1 MiB, holding the operator's unit price table (USD per audio second,
// character and image) in the snapshot format pkg/pricing validates. An unset
// setting configures no table.
func (Gateway) UnitPricingFile() ([]byte, error) {
	name := os.Getenv("YABANIN_UNIT_PRICING_FILE")
	if name == "" {
		return nil, nil
	}
	if !filepath.IsAbs(name) {
		return nil, errors.New("unit pricing: expected absolute file path")
	}
	raw, err := readUnitPricingFile(name)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("unit pricing: %s: file is empty", name)
	}
	return raw, nil
}

// readUnitPricingFile opens the file below its parent directory as an os.Root,
// so a symlink swapped in at the configured path cannot redirect the read. A
// missing file reports its own reason rather than a wrong file type.
func readUnitPricingFile(name string) (raw []byte, err error) {
	dir, base := filepath.Split(name)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("unit pricing: %s: %w", name, err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	before, err := root.Lstat(base)
	if err != nil {
		return nil, fmt.Errorf("unit pricing: %s: %w", name, err)
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("unit pricing: %s: expected a regular file", name)
	}
	f, err := root.Open(base)
	if err != nil {
		return nil, fmt.Errorf("unit pricing: %s: %w", name, err)
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return nil, fmt.Errorf("unit pricing: %s: file changed while reading", name)
	}
	raw, err = io.ReadAll(io.LimitReader(f, maxUnitPricingFile+1))
	if err != nil {
		return nil, fmt.Errorf("unit pricing: %s: %w", name, err)
	}
	if len(raw) > maxUnitPricingFile {
		return nil, fmt.Errorf("unit pricing: %s: file size limit %d bytes", name, maxUnitPricingFile)
	}
	return raw, nil
}
