package scheduler

import (
	"context"
	"log/slog"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
)

// JobNameHeadroomBacklogPull is the canonical name used in audit rows.
const JobNameHeadroomBacklogPull = "headroom_backlog_pull"

// HeadroomBacklogPullJob offers opt-in labelled backlog issues to pooled
// agents with spare quota. Each cycle's picks are recorded in the job's audit
// row, in dry-run mode too. A failed or missed cycle is never replayed.
func HeadroomBacklogPullJob(pull service.HeadroomBacklogPull) JobSpec {
	return JobSpec{
		Name: JobNameHeadroomBacklogPull, Cadence: 15 * time.Minute, CatchUpMode: CatchUpLatestOnly, CatchUpWindow: 15 * time.Minute,
		RunTimeout: 2 * time.Minute, StaleTimeout: 5 * time.Minute, HeartbeatInterval: 30 * time.Second,
		AllowStaleReentry: false, MaxAttempts: 1, Scopes: StaticScopes(ScopeGlobal),
		Handler: func(ctx context.Context, _ HandlerInput) (HandlerResult, error) {
			picks, err := pull.Run(ctx)
			var started int64
			if !pull.DryRun {
				started = int64(len(picks))
			}
			if len(picks) > 0 {
				slog.Info("headroom backlog pull", "dry_run", pull.DryRun, "label", pull.Label, "picks", picks)
			}
			return HandlerResult{
				RowsAffected: started,
				Result:       map[string]any{"dry_run": pull.DryRun, "label": pull.Label, "picks": picks},
			}, err
		},
	}
}
