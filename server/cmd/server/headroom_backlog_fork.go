package main

import (
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/multica-ai/multica/server/internal/scheduler"
	"github.com/multica-ai/multica/server/internal/service"
)

// headroomBacklogPullFromEnv reports false unless the pull is switched on.
// An enabled pull still only reports its picks until dry run is switched off,
// and an unparseable value falls back to the safe default of either switch.
func headroomBacklogPullFromEnv(tasks *service.TaskService) (service.HeadroomBacklogPull, bool) {
	label := strings.TrimSpace(os.Getenv("MULTICA_BACKLOG_PULL_LABEL"))
	if label == "" {
		label = service.DefaultHeadroomBacklogLabel
	}
	maxPerCycle := 1
	if raw := strings.TrimSpace(os.Getenv("MULTICA_BACKLOG_PULL_MAX_PER_CYCLE")); raw != "" {
		// Zero is honoured, and so is what an unparseable value becomes: a cap
		// that cannot be read starts nothing.
		maxPerCycle, _ = strconv.Atoi(raw)
	}
	return service.HeadroomBacklogPull{
		Tasks:       tasks,
		Label:       label,
		MaxPerCycle: maxPerCycle,
		DryRun:      envBool("MULTICA_BACKLOG_PULL_DRY_RUN", true),
	}, envBool("MULTICA_BACKLOG_PULL_ENABLED", false)
}

func registerHeadroomBacklogPull(mgr *scheduler.Manager, tasks *service.TaskService) {
	pull, enabled := headroomBacklogPullFromEnv(tasks)
	if !enabled {
		return
	}
	if err := mgr.Register(scheduler.HeadroomBacklogPullJob(pull)); err != nil {
		slog.Error("scheduler: register headroom backlog pull", "error", err)
	}
}
