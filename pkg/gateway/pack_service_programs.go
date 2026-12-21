package cli

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// packServiceHost is the one place this gateway declares that it discharges a
// program's remote_evaluate checks itself: runPackServiceCheck executes them.
var packServiceHost = profile.DefaultCapabilities().WithRemoteEvaluate(1)

// packServicePrograms is the startup snapshot of operator-pinned service
// programs, per organization in file order. It is never registered as verticals,
// and nothing mutates it once built.
type packServicePrograms map[string][]*profile.Program

// loadPackServicePrograms verifies every pinned program against its pin and this
// host's capabilities, or pins nothing. An unset file pins no programs.
func loadPackServicePrograms(cfg config.Gateway, log *slog.Logger) (packServicePrograms, error) {
	rows, err := cfg.PackServicePrograms()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return packServicePrograms{}, nil
	}
	out := make(packServicePrograms)
	for _, row := range rows {
		dir, base := filepath.Split(row.Path)
		program, err := pinnedProgram(dir, strings.TrimSuffix(base, ".json"), row)
		if err != nil {
			return nil, fmt.Errorf("pack service programs: organization %s: %s: %w", row.OrgID, row.Path, err)
		}
		out[row.OrgID] = append(out[row.OrgID], program)
	}
	log.Info("pack service programs pinned", "programs", len(rows), "organizations", len(out))
	return out, nil
}

// pinnedProgram loads one pinned file through the verified profile loader. A
// profile without a program is a mismatched pin.
func pinnedProgram(dir, id string, row config.PackServiceProgram) (*profile.Program, error) {
	pack, err := profile.LoadForHost(dir, id, policy.Region(row.Region), row.SHA256, packServiceHost)
	if err != nil {
		return nil, err
	}
	program, err := pack.Program()
	if err != nil {
		return nil, err
	}
	return program, nil
}
