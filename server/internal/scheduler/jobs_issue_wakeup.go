package scheduler

import (
	"context"
	"errors"
	"time"
)

type IssueWakeupDispatcher interface {
	RearmANXWaits(context.Context) error
	Tick(context.Context) error
}

// Receipts and due times persist independently of the scheduler's plan bucket.
// A missed bucket therefore cannot drop a one-shot wakeup.
func IssueWakeupJob(dispatcher IssueWakeupDispatcher) JobSpec {
	return JobSpec{
		Name: "issue_wakeup_dispatch", Cadence: 30 * time.Second, CatchUpMode: CatchUpLatestOnly, CatchUpWindow: time.Hour,
		RunTimeout: 45 * time.Second, StaleTimeout: time.Minute, HeartbeatInterval: 10 * time.Second,
		AllowStaleReentry: true, MaxAttempts: 1, Scopes: StaticScopes(ScopeGlobal),
		Handler: func(ctx context.Context, _ HandlerInput) (HandlerResult, error) {
			return HandlerResult{}, errors.Join(dispatcher.RearmANXWaits(ctx), dispatcher.Tick(ctx))
		},
	}
}
