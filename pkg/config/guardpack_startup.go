package config

import (
	"errors"
	"os"
	"strings"
)

// GuardPackStartupMode identifies the source of guard pack configuration at startup.
type GuardPackStartupMode string

const (
	// GuardPackStartupDatabase selects database configuration (the default).
	GuardPackStartupDatabase GuardPackStartupMode = "database"
	// GuardPackStartupEnv selects environment configuration.
	GuardPackStartupEnv GuardPackStartupMode = "env"
)

const guardPackStartupEnvVar = "YABANIN_GUARD_PACK_STARTUP"

// GuardPackStartup reads YABANIN_GUARD_PACK_STARTUP on each call. Blank values
// select database mode. Other values are trimmed and matched case-insensitively.
func (Gateway) GuardPackStartup() (GuardPackStartupMode, error) {
	switch GuardPackStartupMode(strings.ToLower(strings.TrimSpace(os.Getenv(guardPackStartupEnvVar)))) {
	case "", GuardPackStartupDatabase:
		return GuardPackStartupDatabase, nil
	case GuardPackStartupEnv:
		return GuardPackStartupEnv, nil
	default:
		return "", errors.New(guardPackStartupEnvVar + " must be database or env")
	}
}
