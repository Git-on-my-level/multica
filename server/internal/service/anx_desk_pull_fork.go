package service

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// anxOutcomePollInterval is how long a wait on an ANX ask can outlast an answer
// whose webhook was lost.
const anxOutcomePollInterval = 10 * time.Minute

// ANXAskPuller reads an ask from ANX Desk and records its current state the way
// a delivery would.
type ANXAskPuller func(ctx context.Context, workspace pgtype.UUID, askID string) error

var anxAskPuller atomic.Pointer[ANXAskPuller]

// SetANXAskPuller installs the process's Desk connection; nil removes it.
func SetANXAskPuller(pull ANXAskPuller) {
	if pull == nil {
		anxAskPuller.Store(nil)
		return
	}
	anxAskPuller.Store(&pull)
}

// pullANXAsk refreshes an unanswered ask in the background, since the caller
// holds the wait's row lock and must not wait for Desk. Recording an answer
// waits for that lock and then makes the rule due. v1 asks have no read API.
func (s *IssueWakeupService) pullANXAsk(ctx context.Context, workspace pgtype.UUID, askID string) {
	pull := anxAskPuller.Load()
	if pull == nil || !ValidDeskAskID(askID) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		err := (*pull)(ctx, workspace, askID)
		if err == nil {
			return
		}
		slog.WarnContext(ctx, "ANX Desk fallback check failed", "ask_id", askID, "error", err)
		if err := s.noteANXPullFailure(ctx, workspace, askID, err); err != nil {
			slog.WarnContext(ctx, "record ANX Desk fallback failure", "ask_id", askID, "error", err)
		}
	}()
}

// noteANXPullFailure shows the failure on the waiting rules. Their next check
// clears it.
func (s *IssueWakeupService) noteANXPullFailure(ctx context.Context, workspace pgtype.UUID, askID string, failure error) error {
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE issue_wakeup SET last_error=$3
		WHERE workspace_id=$1 AND enabled AND condition->>'type'='anx_outcome' AND condition->>'ask_id'=$2`,
		workspace, askID, conditionDiagnosticPrefix+"could not check the ask on ANX Desk: "+failure.Error()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RearmANXWaits schedules the fallback check for waits without one. Servers
// from before the check left every unanswered wait that way, and can still do
// so while they are being replaced.
func (s *IssueWakeupService) RearmANXWaits(ctx context.Context) error {
	tx, err := s.Tasks.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE issue_wakeup SET next_fire_at=now() WHERE id IN (
		SELECT id FROM issue_wakeup
		WHERE enabled AND next_fire_at IS NULL AND condition->>'type'='anx_outcome'
		FOR UPDATE SKIP LOCKED)`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
