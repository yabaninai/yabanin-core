package main

import "testing"

func TestRunRejectsInvalidPort(t *testing.T) {
	for _, port := range []string{"0", "-1", "65536", "port"} {
		if err := run(port); err == nil || err.Error() != "MOCK_PROVIDER_PORT must be a port from 1 to 65535" {
			t.Errorf("invalid port %q returned %v", port, err)
		}
	}
}
