package main

import (
	"testing"

	"github.com/multica-ai/multica/server/internal/service"
)

func TestBlockedRunCapFromEnv(t *testing.T) {
	for raw, want := range map[string]int32{
		"": service.DefaultBlockedRunCap, "0": 0, "8": 8,
		"-1": service.DefaultBlockedRunCap, "five": service.DefaultBlockedRunCap,
	} {
		if got := blockedRunCapFromEnv(raw); got != want {
			t.Errorf("blockedRunCapFromEnv(%q) = %d, want %d", raw, got, want)
		}
	}
}
