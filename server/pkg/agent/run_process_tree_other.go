//go:build !linux && !darwin && !windows

package agent

import (
	"log/slog"
	"os/exec"
)

func registerRunOwnedProcessTree(*exec.Cmd, *slog.Logger) error { return nil }
func cleanupRunOwnedProcessTree(*exec.Cmd) error                { return nil }
