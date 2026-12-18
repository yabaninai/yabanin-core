package trcli

import (
	"crypto/ed25519"
	"os"
	"path/filepath"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/spf13/cobra"
)

func packPreviewOption(cmd *cobra.Command, name string) (string, error) {
	if !cmd.Flags().Changed(name) {
		return "", nil
	}
	values, err := cmd.Flags().GetStringArray(name)
	if err != nil || len(values) != 1 || values[0] == "" {
		return "", errPackPreview
	}
	return values[0], nil
}

func packPreviewVerifier(cmd *cobra.Command) (guardhooks.SignatureVerifier, error) {
	entry, err := packPreviewOption(cmd, "trusted-key")
	if err != nil || entry == "" {
		return nil, err
	}
	id, key, err := guardhooks.ParseInlineVerifierKey(entry)
	if err != nil {
		return nil, errPackPreview
	}
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{id: key})
	if err != nil {
		return nil, errPackPreview
	}
	return verifier, nil
}

// Do not block on a pipe supplied in an offline transfer.
func checkSignedPreviewFiles(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return errPackPreview
	}
	var invalid bool
	for _, name := range []string{filepath.Base(path), "detector.json"} {
		info, err := root.Stat(name)
		if err != nil || !info.Mode().IsRegular() {
			invalid = true
			break
		}
	}
	if err := root.Close(); err != nil || invalid {
		return errPackPreview
	}
	return nil
}
