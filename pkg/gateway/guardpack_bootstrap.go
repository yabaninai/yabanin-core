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

func guardPackBootstrapSources(packCfg config.GuardPackConfig, l *slog.Logger) ([]guardhooks.PackSource, error) {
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
		if filepath.Base(packID) != packID || packID == "." || packID == ".." {
			return nil, fmt.Errorf("invalid active pack ID %q", packID)
		}
		if _, exists := seen[packID]; exists {
			return nil, fmt.Errorf("duplicate active pack ID %q", packID)
		}
		seen[packID] = struct{}{}
		manifestPath := packCfg.GuardPackManifestPath(packID)
		manifest, err := os.ReadFile(manifestPath) // #nosec G304 -- packID must be a single path component and root is operator-configured.
		if err != nil {
			return nil, fmt.Errorf("read manifest for guard pack %q: %w", packID, err)
		}
		sources = append(sources, guardhooks.PackSource{Root: filepath.Dir(manifestPath), Manifest: manifest})
	}
	return sources, nil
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
