package config_test

// Both ends of the admission signal must agree on the durable buffer limit.

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/services/loggerd/consumer"
)

func TestDefaultHistoryProbeMaxEntriesMatchesConsumer(t *testing.T) {
	got := config.DefaultGateway().HistoryProbeMaxEntries
	want := int64(consumer.DefaultHistoryBufferMaxEntries)
	if got != want {
		t.Fatalf("gateway history probe default %d != loggerd buffer bound %d — keep the pairing, or change both sides deliberately and document the split",
			got, want)
	}
}
