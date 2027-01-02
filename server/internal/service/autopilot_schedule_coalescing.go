package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const scheduledRunCoalescedReason = "superseded by a newer queued occurrence of the same schedule"

func (s *AutopilotService) dispatchScheduledRunOnlyPlan(
	ctx context.Context, ap db.Autopilot, triggerID pgtype.UUID, payload []byte, plannedAt pgtype.Timestamptz,
) (*db.AutopilotRun, error) {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)

	// Match schedule recovery and assignment lock order: squad, agent, then
	// autopilot. Enqueue and runtime teardown both need the agent row.
	assignee := ap.AssigneeID
	if ap.AssigneeType == "squad" {
		squad, err := q.LockSquadForAutopilotAssignment(ctx, db.LockSquadForAutopilotAssignmentParams{
			ID: ap.AssigneeID, WorkspaceID: ap.WorkspaceID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		assignee = squad.LeaderID
	}
	if assignee.Valid {
		_, err := q.LockAgentForAutopilotAssignment(ctx, db.LockAgentForAutopilotAssignmentParams{
			ID: assignee, WorkspaceID: ap.WorkspaceID,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	if _, err := q.LockAutopilotRunAdmission(ctx, ap.ID); err != nil {
		return nil, err
	}
	current, err := q.GetAutopilot(ctx, ap.ID)
	if err != nil {
		return nil, err
	}
	if current.AssigneeID != ap.AssigneeID || current.AssigneeType != ap.AssigneeType ||
		current.ExecutionMode != "run_only" || current.Status != "active" {
		return nil, fmt.Errorf("autopilot changed before scheduled admission")
	}

	var afterCommit []func(*AutopilotService)
	scoped := *s
	scoped.Queries = q
	scoped.TxStarter = tx // Quota commits a savepoint within this transaction.
	scoped.afterAdmissionCommit = func(effect func(*AutopilotService)) {
		afterCommit = append(afterCommit, effect)
	}
	//txconn:ignore reads run on this transaction and pool effects wait in afterCommit until it commits
	run, err := scoped.dispatchAutopilotForPlan(ctx, current, triggerID, "schedule", payload, plannedAt, true)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, effect := range afterCommit {
		effect(s)
	}
	return run, nil
}

func (s *AutopilotService) coalesceOlderScheduledTasks(ctx context.Context, ap db.Autopilot, latest db.AutopilotRun) error {
	cancelled, err := s.Queries.CancelOlderQueuedScheduledAutopilotTasks(ctx, db.CancelOlderQueuedScheduledAutopilotTasksParams{
		AutopilotID: ap.ID, TriggerID: latest.TriggerID, PlannedAt: latest.PlannedAt,
		Reason: pgtype.Text{String: scheduledRunCoalescedReason, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("cancel older scheduled tasks: %w", err)
	}
	for _, task := range cancelled {
		run, err := s.skipAutopilotRun(ctx, db.UpdateAutopilotRunSkippedParams{
			ID:            task.AutopilotRunID,
			FailureReason: pgtype.Text{String: scheduledRunCoalescedReason, Valid: true},
			ReasonCode:    pgtype.Text{String: string(dispatch.ReasonScheduleCoalesced), Valid: true},
		})
		if err != nil {
			return fmt.Errorf("settle superseded scheduled run: %w", err)
		}
		skipped := run
		// Under scheduled admission the run row is still uncommitted; publish
		// once the transaction commits, like the cancel broadcast below.
		s.afterAutopilotCommit(func(s *AutopilotService) {
			s.publishRunDone(ap.WorkspaceID.String(), skipped, "skipped")
		})
	}
	if len(cancelled) > 0 {
		s.afterAutopilotCommit(func(s *AutopilotService) {
			s.TaskSvc.BroadcastCancelledTasks(ctx, ap.WorkspaceID.String(), cancelled)
		})
	}
	return nil
}
