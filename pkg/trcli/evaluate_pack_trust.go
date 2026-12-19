package trcli

import (
	"crypto/ed25519"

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
	return packVerifierOption(cmd, "trusted-key")
}

func packVerifierOption(cmd *cobra.Command, name string) (guardhooks.SignatureVerifier, error) {
	entry, err := packPreviewOption(cmd, name)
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

func packPreviewManifestPath(cmd *cobra.Command) (string, error) {
	if cmd.Flags().Changed("coverage") {
		return packPreviewOption(cmd, "manifest")
	}
	return lastPreviewPath(cmd, "manifest")
}

// Text previews historically use the final path when a flag is repeated.
func lastPreviewPath(cmd *cobra.Command, flag string) (string, error) {
	paths, err := cmd.Flags().GetStringArray(flag)
	if err != nil || len(paths) == 0 {
		return "", errPackPreview
	}
	return paths[len(paths)-1], nil
}
