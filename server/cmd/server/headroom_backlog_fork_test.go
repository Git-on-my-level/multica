package main

import (
	"testing"

	"github.com/multica-ai/multica/server/internal/service"
)

func TestHeadroomBacklogPullFromEnvDefaultsToInert(t *testing.T) {
	for _, name := range []string{"ENABLED", "DRY_RUN", "LABEL", "MAX_PER_CYCLE"} {
		t.Setenv("MULTICA_BACKLOG_PULL_"+name, "")
	}
	pull, enabled := headroomBacklogPullFromEnv(nil)
	if enabled || !pull.DryRun || pull.Label != service.DefaultHeadroomBacklogLabel || pull.MaxPerCycle != 1 {
		t.Fatalf("defaults = %+v, enabled %v", pull, enabled)
	}

	t.Setenv("MULTICA_BACKLOG_PULL_ENABLED", "true")
	t.Setenv("MULTICA_BACKLOG_PULL_DRY_RUN", "nope")
	if pull, enabled = headroomBacklogPullFromEnv(nil); !enabled || !pull.DryRun {
		t.Fatalf("an unparseable dry-run value must stay dry: %+v, enabled %v", pull, enabled)
	}
	t.Setenv("MULTICA_BACKLOG_PULL_DRY_RUN", "false")
	if pull, _ = headroomBacklogPullFromEnv(nil); pull.DryRun {
		t.Fatal("dry run was not switched off")
	}
	for raw, want := range map[string]int{"0": 0, "3": 3, "many": 0} {
		t.Setenv("MULTICA_BACKLOG_PULL_MAX_PER_CYCLE", raw)
		if pull, _ = headroomBacklogPullFromEnv(nil); pull.MaxPerCycle != want {
			t.Fatalf("cap %q = %d, want %d", raw, pull.MaxPerCycle, want)
		}
	}
}
