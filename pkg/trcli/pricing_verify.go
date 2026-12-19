package trcli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/reireirei/yabanin/pkg/pricing"
)

const (
	refPackPrevNotRequested = "not_requested"
	refPackPrevVerified     = "verified"
)

type refPackVerifyReport struct {
	Verified          bool               `json:"verified"`
	Models            int                `json:"models"`
	TokenRates        refTokenRateCounts `json:"token_rates"`
	CatalogVersion    string             `json:"catalog_version"`
	CatalogDigest     string             `json:"catalog_digest"`
	PackSHA256        string             `json:"pack_sha256"`
	PackSchemaVersion int                `json:"pack_schema_version"`
	GeneratedAt       string             `json:"generated_at"`
	Previous          string             `json:"previous"`
	PreviousDigest    string             `json:"previous_digest,omitempty"`
}

func readRefPackSnapshot(path string) ([]byte, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(resolved)
}

func pricingRefVerifyCmd() *cobra.Command {
	var packPath, prevPath string
	var asJSON bool
	cmd := &cobra.Command{
		Use:          "verify",
		SilenceUsage: true,
		Short:        "Verify a reference pack envelope offline (schema + both digests)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("previous") && prevPath == "" {
				return fmt.Errorf("--previous requires a predecessor pack path")
			}
			body, err := readRefPackSnapshot(packPath)
			if err != nil {
				return err
			}
			pack, cat, err := pricing.LoadRefPack(body)
			if err != nil {
				return err
			}
			prev, err := verifyRefPackPredecessor(prevPath, body, cat.Supersedes)
			if err != nil {
				return err
			}
			if asJSON {
				return writeRefPackVerifyJSON(cmd, pack, cat, prev)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(),
				"catalog: yabanin-catalog@%s %s sha256:%s\nmodels: %d\npack_sha256: %s\nschema_version: %d\n",
				cat.Version, cat.GeneratedAt, pack.CatalogDigest, len(cat.Models), pack.PackSHA256, pack.PackSchemaVersion)
			if err == nil && prev.state == refPackPrevVerified {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "previous: verified %s\n", prev.digest)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&packPath, "pack", "", "reference pack JSON path")
	cmd.Flags().StringVar(&prevPath, "previous", "", "verify the direct predecessor at this path and report its digest")
	cmd.Flags().BoolVar(&asJSON, "json", false, "write verification results as JSON")
	_ = cmd.MarkFlagRequired("pack")
	return cmd
}

type refPackPredecessor struct {
	state  string
	digest string
}

func verifyRefPackPredecessor(prevPath string, packBody []byte, supersedes string) (refPackPredecessor, error) {
	if prevPath == "" {
		return refPackPredecessor{state: refPackPrevNotRequested}, nil
	}
	prevBody, err := readRefPackSnapshot(prevPath)
	if err != nil {
		return refPackPredecessor{}, err
	}
	if err := pricing.VerifyRefPackChain(prevBody, packBody); err != nil {
		return refPackPredecessor{}, fmt.Errorf("--previous: %w", err)
	}
	return refPackPredecessor{state: refPackPrevVerified, digest: supersedes}, nil
}

func writeRefPackVerifyJSON(cmd *cobra.Command, pack *pricing.RefPack, cat pricing.Catalog, prev refPackPredecessor) error {
	report := refPackVerifyReport{
		Verified:          true,
		Models:            len(cat.Models),
		TokenRates:        countRefTokenRates(cat.Models),
		CatalogVersion:    cat.Version,
		CatalogDigest:     pack.CatalogDigest,
		PackSHA256:        pack.PackSHA256,
		PackSchemaVersion: pack.PackSchemaVersion,
		GeneratedAt:       cat.GeneratedAt,
		Previous:          prev.state,
		PreviousDigest:    prev.digest,
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(report)
}

type refTokenRateCounts struct {
	Known   int `json:"known"`
	Free    int `json:"free"`
	Unknown int `json:"unknown"`
}

// Count sealed input/output pairs, not currently serveable prices.
func countRefTokenRates(models []pricing.RefModel) refTokenRateCounts {
	var counts refTokenRateCounts
	for i := range models {
		in, hasInput := pricing.RateAmount(models[i], pricing.AxisInput)
		out, hasOutput := pricing.RateAmount(models[i], pricing.AxisOutput)
		switch {
		case !hasInput || !hasOutput:
			counts.Unknown++
		case in == 0 && out == 0:
			counts.Free++
		default:
			counts.Known++
		}
	}
	return counts
}
