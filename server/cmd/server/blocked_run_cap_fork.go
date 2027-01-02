package main

import (
	"log/slog"
	"strconv"

	"github.com/multica-ai/multica/server/internal/service"
)

// blockedRunCapFromEnv reads MULTICA_BLOCKED_RUN_CAP: how many runs in a row may
// leave a blocked issue without progress before automatic runs pause. 0 turns
// the cap off; anything unusable keeps the default, so a typo cannot disable it.
func blockedRunCapFromEnv(raw string) int32 {
	if raw == "" {
		return service.DefaultBlockedRunCap
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v < 0 {
		slog.Warn("invalid env var, using default", "name", "MULTICA_BLOCKED_RUN_CAP", "value", raw, "default", service.DefaultBlockedRunCap)
		return service.DefaultBlockedRunCap
	}
	return int32(v)
}
