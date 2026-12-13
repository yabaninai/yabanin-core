package cli

// When history admission is enabled, check loggerd's signal and stream
// depth. Missing dependencies must fail startup. Serving through a history
// outage requires explicit allow_loss.

import (
	"fmt"
	"log/slog"

	"github.com/redis/go-redis/v9"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
)

// buildHistoryAdmission requires Redis and the same stream name as loggerd
// when enabled. Reject invalid bounds at startup even for callers that
// bypass config validation. Unknown modes default to reject.
func buildHistoryAdmission(cfg config.Gateway, rdb *redis.Client, l *slog.Logger) (*budget.HistoryAdmission, error) {
	if !cfg.HistoryAdmissionEnabled {
		//nolint:nilnil // documented off contract: (nil, nil) is the disabled knob, not an error
		return nil, nil
	}
	if rdb == nil {
		return nil, fmt.Errorf("history_admission_enabled requires Redis (env YABANIN_HISTORY_ADMISSION): the loggerd admission signal and stream-depth probe are unwireable without it")
	}
	if cfg.EventStream == "" {
		return nil, fmt.Errorf("history_admission_enabled requires event_stream: the probe must watch the same stream loggerd consumes")
	}
	if cfg.HistoryProbeMaxEntries < 0 {
		return nil, fmt.Errorf("history_probe_max_entries must be >= 0 (env YABANIN_HISTORY_PROBE_MAX_ENTRIES), got %d", cfg.HistoryProbeMaxEntries)
	}
	mode := budget.ResolveHistoryMode(cfg.HistoryMode)
	probe := budget.NewRedisHistoryProbe(rdb, cfg.EventStream, cfg.HistoryProbeMaxEntries)
	return budget.NewHistoryAdmission(probe, mode, l.With("component", "history-admission")), nil
}

// logHistoryAdmissionArmed emits the operator-facing arming line: the
// resolved outage policy, the watched stream (the probe's signal key is
// namespaced by it — it must equal loggerd's stream_name), the depth bound,
// and how the gate composes with the reservations money leg.
func logHistoryAdmissionArmed(w *gatewayWiring, h *budget.HistoryAdmission, gateMode budget.Mode) {
	w.l.Info("history admission armed",
		"mode", string(h.Mode()),
		"probe_stream", w.cfg.EventStream,
		"probe_max_entries", w.cfg.HistoryProbeMaxEntries,
		"reservations_gate", string(gateMode))
}
