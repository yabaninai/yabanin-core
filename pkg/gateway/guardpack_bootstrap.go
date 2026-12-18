package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

var errGuardPackRootUnavailable = errors.New("guard pack bootstrap root unavailable")

func guardPackBootstrapSources(packCfg config.GuardPackConfig, l *slog.Logger, verifier guardhooks.SignatureVerifier) ([]guardhooks.PackSource, error) {
	if len(packCfg.ActivePacks) == 0 {
		return nil, errors.New("pack directory configured but no active pack IDs configured")
	}
	info, err := os.Stat(packCfg.Dir)
	if err != nil {
		l.Warn("guard pack directory is not accessible — running with built-in guard hooks only", "dir", packCfg.Dir, "reason", err)
		return nil, errGuardPackRootUnavailable
	}
	if !info.IsDir() {
		l.Warn("guard pack path is not a directory — running with built-in guard hooks only", "dir", packCfg.Dir)
		return nil, errGuardPackRootUnavailable
	}
	sources := make([]guardhooks.PackSource, 0, len(packCfg.ActivePacks))
	seen := make(map[string]struct{}, len(packCfg.ActivePacks))
	for _, packID := range packCfg.ActivePacks {
		if _, exists := seen[packID]; exists {
			return nil, fmt.Errorf("duplicate active pack ID %q", packID)
		}
		seen[packID] = struct{}{}
		source, err := loadGuardPackBootstrapSource(packCfg, packID, verifier)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func loadGuardPackBootstrapSource(packCfg config.GuardPackConfig, packID string, verifier guardhooks.SignatureVerifier) (guardhooks.PackSource, error) {
	if !guardhooks.ValidDurablePackID(packID) {
		return guardhooks.PackSource{}, fmt.Errorf("invalid active pack ID %q", packID)
	}
	manifestPath := packCfg.GuardPackManifestPath(packID)
	manifest, err := os.ReadFile(manifestPath) // #nosec G304 -- packID must be a single path component and root is operator-configured.
	if err != nil {
		return guardhooks.PackSource{}, fmt.Errorf("read manifest for guard pack %q: %w", packID, err)
	}
	decoded, err := guardhooks.DecodePackManifestWithVerifier(manifest, verifier)
	if err != nil {
		return guardhooks.PackSource{}, fmt.Errorf("decode manifest for guard pack %q: %w", packID, err)
	}
	if decoded.PackID != packID {
		return guardhooks.PackSource{}, fmt.Errorf("pack ID %q does not match directory %q", decoded.PackID, packID)
	}
	if !guardhooks.ValidDurablePackVersion(decoded.PackVersion) {
		return guardhooks.PackSource{}, fmt.Errorf("invalid version for guard pack %q", packID)
	}
	return guardhooks.PackSource{Root: filepath.Dir(manifestPath), Manifest: manifest}, nil
}

func guardPackMode(mode guardhooks.Mode, configured string) (guardhooks.Mode, error) {
	switch strings.ToLower(configured) {
	case "":
		return mode, nil
	case "shadow":
		return guardhooks.ModeLog, nil
	default:
		return "", fmt.Errorf("startup refused (guard pack): invalid YABANIN_GUARD_PACK_MODE %q (expected empty or shadow)", configured)
	}
}
