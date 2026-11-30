// Package version holds build information injected with -ldflags.
package version

import (
	"fmt"
	"runtime"
)

// Set via -ldflags "-X github.com/trungdlp/alertmanager-telegram-bot/internal/version.Version=...".
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String returns a human readable version line.
func String() string {
	return fmt.Sprintf("alertmanager-telegram-bot %s (commit %s, built %s, %s)", Version, Commit, Date, runtime.Version())
}
