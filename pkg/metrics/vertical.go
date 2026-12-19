package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// VerticalChatOutcomesTotal excludes tenant IDs, matched markers and arbitrary profile labels.
var VerticalChatOutcomesTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Subsystem: subsystem,
		Name:      "vertical_chat_outcomes_total",
		Help:      "Chat projections annotated or denied by one or more vertical packs.",
	},
	[]string{"outcome"},
)
