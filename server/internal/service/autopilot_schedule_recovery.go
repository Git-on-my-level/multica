package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/agentsecret"
	"github.com/multica-ai/multica/server/internal/dispatch"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const (
	autopilotScheduleRecoveryDelay  = 60 * time.Second
	autopilotScheduleRecoveryWindow = 15 * time.Minute
)

func (s *AutopilotService) captureAutopilotScheduleRevision(ctx context.Context, ap db.Autopilot, triggerID pgtype.UUID, plan time.Time) pgtype.Text {
	trigger, err := s.Queries.GetAutopilotTrigger(ctx, triggerID)
	if err != nil || trigger.AutopilotID != ap.ID || !trigger.Enabled || trigger.Kind != "schedule" {
		return pgtype.Text{}
	}
	// A concurrent trigger edit can move the occurrence between planning and
	// dispatch. An occurrence that cannot be attributed to this rule is ineligible.
	occurrence, err := NextOccurrenceAfterUTC(trigger.CronExpression.String, trigger.Timezone.String, plan.Add(-time.Nanosecond))
	if err != nil || !occurrence.Equal(plan) {
		return pgtype.Text{}
	}
	agent, _, err := s.resolveAutopilotLeader(ctx, ap)
	if err != nil {
		return pgtype.Text{}
	}
	revision, err := loadAutopilotScheduleRevision(ctx, s.Queries, ap, trigger, agent)
	if err != nil {
		slog.Warn("read autopilot schedule revision", "autopilot_id", ap.ID, "error", err)
	}
	return revision
}

func loadAutopilotScheduleRevision(ctx context.Context, q *db.Queries, ap db.Autopilot, trigger db.AutopilotTrigger, agent db.Agent) (pgtype.Text, error) {
	bindings, err := q.ListEnabledAgentMcpServers(ctx, agent.ID)
	if err != nil {
		return pgtype.Text{}, err
	}
	return autopilotScheduleRevision(ctx, q, ap, trigger, agent, bindings)
}

func autopilotScheduleRevision(
	ctx context.Context, q *db.Queries, ap db.Autopilot, trigger db.AutopilotTrigger, agent db.Agent,
	bindings []db.ListEnabledAgentMcpServersRow,
) (pgtype.Text, error) {
	heads, err := q.GetAutopilotScheduleRuleHeads(ctx, db.GetAutopilotScheduleRuleHeadsParams{
		AutopilotID: ap.ID, WorkspaceID: ap.WorkspaceID,
	})
	if err != nil {
		return pgtype.Text{}, err
	}
	if len(heads) == 0 || !heads[0].CreatedAt.Valid ||
		(len(heads) > 1 && heads[0].CreatedAt.Time.Equal(heads[1].CreatedAt.Time)) {
		return pgtype.Text{}, nil
	}
	// Display clocks also move on dispatch. Use the immutable rule head
	// and the execution inputs delivered by task claim.
	config := struct {
		Rule, Project, Assignee, Agent, Runtime, Trigger, TriggerOwner, AgentOwner       pgtype.UUID
		AssigneeType, Title, Status, ExecutionMode, RuntimeMode, AgentName, Instructions string
		Prompt, Cron, Timezone, Model, ThinkingLevel, ServiceTier, SystemKey             pgtype.Text
		RuntimeConfig, DisabledRuntimeSkills                                             []byte
		SecretColumnsFingerprint                                                         [32]byte
		ComposioToolkitAllowlist                                                         []string
		WorkspaceMCPBindings                                                             []db.ListEnabledAgentMcpServersRow
	}{
		Rule: heads[0].ID, Project: ap.ProjectID, Assignee: ap.AssigneeID,
		Agent: agent.ID, Runtime: agent.RuntimeID, Trigger: trigger.ID, TriggerOwner: trigger.CreatedByID,
		AgentOwner: agent.OwnerID, AssigneeType: ap.AssigneeType, Title: ap.Title,
		Status: ap.Status, ExecutionMode: ap.ExecutionMode, RuntimeMode: agent.RuntimeMode,
		AgentName: agent.Name, Instructions: agent.Instructions, Prompt: ap.Description,
		Cron: trigger.CronExpression, Timezone: trigger.Timezone, Model: agent.Model,
		ThinkingLevel: agent.ThinkingLevel, ServiceTier: agent.ServiceTier, SystemKey: agent.SystemKey,
		RuntimeConfig: agent.RuntimeConfig, SecretColumnsFingerprint: agentsecret.AgentColumnsFingerprint(agent),
		DisabledRuntimeSkills:    agent.DisabledRuntimeSkills,
		ComposioToolkitAllowlist: agent.ComposioToolkitAllowlist, WorkspaceMCPBindings: bindings,
	}

	encoded, err := json.Marshal(config)
	if err != nil {
		return pgtype.Text{}, err
	}
	hash := sha256.Sum256(encoded)
	return pgtype.Text{String: hex.EncodeToString(hash[:]), Valid: true}, nil
}

// AutopilotScheduleRevisionMatches checks the claim payload's configuration.
// An original may attest to a recovery witness only when it received the
// snapshotted configuration. A queued recovery also rechecks that snapshot.
func (s *AutopilotService) AutopilotScheduleRevisionMatches(
	ctx context.Context, run db.AutopilotRun, ap db.Autopilot, agent db.Agent, bindings []db.ListEnabledAgentMcpServersRow,
) (bool, error) {
	if !run.ScheduleRevision.Valid || !run.TriggerID.Valid || ap.Status != "active" || ap.ExecutionMode != "run_only" {
		return false, nil
	}
	trigger, err := s.Queries.GetAutopilotTrigger(ctx, run.TriggerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if trigger.AutopilotID != ap.ID || !trigger.Enabled || trigger.Kind != "schedule" {
		return false, nil
	}
	revision, err := autopilotScheduleRevision(ctx, s.Queries, ap, trigger, agent, bindings)
	return revision.Valid && revision == run.ScheduleRevision, err
}

// RecoverAutopilotSchedules runs after the ordinary schedule plans for this tick.
// Its database fence also covers interleaved ticks and servers.
func (s *AutopilotService) RecoverAutopilotSchedules(ctx context.Context, now time.Time) error {
	if !s.ScheduleRecoveryEnabled {
		return nil
	}
	candidates, err := s.Queries.ListDueAutopilotScheduleRecoveries(ctx, db.ListDueAutopilotScheduleRecoveriesParams{
		Earliest: recoveryTime(now.Add(-autopilotScheduleRecoveryWindow)),
		Latest:   recoveryTime(now.Add(-autopilotScheduleRecoveryDelay)),
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range candidates {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if err := s.recoverAutopilotSchedule(ctx, id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			failures = append(failures, fmt.Errorf("recover autopilot run %s: %w", id.String(), err))
		}
	}
	return errors.Join(failures...)
}

func (s *AutopilotService) recoverAutopilotSchedule(ctx context.Context, originalID pgtype.UUID) error {
	tx, err := s.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := s.Queries.WithTx(tx)
	original, err := q.GetAutopilotRun(ctx, originalID)
	if err != nil {
		return err
	}
	// Persist terminal suppression independently of the audit evidence so
	// ineligible originals cannot fill the same 32 slots on every tick.
	admissionLocked := false
	suppress := func() error {
		if !admissionLocked {
			if _, err := q.LockAutopilotRunAdmission(ctx, original.AutopilotID); err != nil {
				return err
			}
		}
		if err := q.SuppressAutopilotScheduleRecovery(ctx, original.ID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	ap, err := q.GetAutopilot(ctx, original.AutopilotID)
	if err != nil {
		return err
	}
	if ap.Status != "active" || ap.ExecutionMode != "run_only" {
		return suppress()
	}

	// Match assignment and task enqueue order: squad, agent, then autopilot.
	assignee := ap.AssigneeID
	if ap.AssigneeType == "squad" {
		squad, err := q.LockSquadForAutopilotAssignment(ctx, db.LockSquadForAutopilotAssignmentParams{
			ID: ap.AssigneeID, WorkspaceID: ap.WorkspaceID,
		})
		if errors.Is(err, pgx.ErrNoRows) || squad.ArchivedAt.Valid {
			return suppress()
		}
		if err != nil {
			return err
		}
		assignee = squad.LeaderID
	}
	agent, err := q.LockAgentForAutopilotAssignment(ctx, db.LockAgentForAutopilotAssignmentParams{
		ID: assignee, WorkspaceID: ap.WorkspaceID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return suppress()
	}
	if err != nil {
		return err
	}
	current, err := q.LockAutopilotForUpdate(ctx, db.LockAutopilotForUpdateParams{
		ID: ap.ID, WorkspaceID: ap.WorkspaceID,
	})
	if err != nil {
		return err
	}
	admissionLocked = true
	if current.AssigneeID != ap.AssigneeID || current.AssigneeType != ap.AssigneeType ||
		current.Status != "active" || current.ExecutionMode != "run_only" {
		return suppress()
	}

	now, err := q.AutopilotScheduleRecoveryClock(ctx)
	if err != nil {
		return err
	}
	task, err := q.GetEligibleAutopilotScheduleRecoveryTask(ctx, db.GetEligibleAutopilotScheduleRecoveryTaskParams{
		OriginalID: original.ID,
		Earliest:   recoveryTime(now.Time.Add(-autopilotScheduleRecoveryWindow)),
		Latest:     recoveryTime(now.Time.Add(-autopilotScheduleRecoveryDelay)),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return suppress()
	}
	if err != nil {
		return err
	}
	if task.AgentID != agent.ID || task.RuntimeID != agent.RuntimeID {
		return suppress()
	}

	triggers, err := q.ListAutopilotTriggers(ctx, ap.ID)
	if err != nil {
		return err
	}
	var trigger db.AutopilotTrigger
	for _, candidate := range triggers {
		if candidate.Kind != "schedule" || !candidate.Enabled {
			continue
		}
		if candidate.ID == original.TriggerID {
			trigger = candidate
		}
		next, err := NextOccurrenceAfterUTC(candidate.CronExpression.String, candidate.Timezone.String, original.PlannedAt.Time)
		if err != nil || (!next.IsZero() && !next.After(now.Time)) {
			return suppress()
		}
	}
	if !trigger.ID.Valid {
		return suppress()
	}
	revision, err := loadAutopilotScheduleRevision(ctx, q, current, trigger, agent)
	if err != nil {
		return err
	}
	if !revision.Valid || revision != original.ScheduleRevision {
		return suppress()
	}

	var afterCommit []func(*AutopilotService)
	scoped := *s
	scoped.Queries = q
	scoped.TxStarter = tx // Quota commits a savepoint within the admission transaction.
	scoped.afterAdmissionCommit = func(f func(*AutopilotService)) {
		afterCommit = append(afterCommit, f)
	}
	run, recoveryTask, err := scoped.admitAutopilotScheduleRecovery(ctx, current, original)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if recoveryTask.ID.Valid {
		s.notifyAutopilotTaskEnqueued(ctx, current, run, recoveryTask)
		s.captureAutopilotRunStarted(current, run, run.Source)
		s.publishAutopilotRunStarted(current, run)
	} else {
		s.publishRunDone(current.WorkspaceID.String(), run, run.Status)
	}
	for _, effect := range afterCommit {
		effect(s)
	}
	return nil
}

func recoveryTime(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.UTC(), Valid: true}
}

func (s *AutopilotService) admitAutopilotScheduleRecovery(
	ctx context.Context, ap db.Autopilot, original db.AutopilotRun,
) (db.AutopilotRun, db.AgentTaskQueue, error) {
	params := db.CreateAutopilotRunParams{
		ID: dbid.NewV7(), AutopilotID: ap.ID, TriggerID: original.TriggerID,
		Source: "schedule", Status: "running", TriggerPayload: original.TriggerPayload,
		SquadID: original.SquadID, ScheduleRevision: original.ScheduleRevision,
		RecoveryOfRunID: original.ID, RecoveryPlannedAt: original.PlannedAt,
	}
	noTask := db.AgentTaskQueue{}
	reason, code, skip := s.shouldSkipDispatch(ctx, ap, pgtype.UUID{}, original.TriggerID)
	var run db.AutopilotRun
	if !skip {
		var err error
		run, _, err = s.createAutopilotRunWithQuota(ctx, ap.WorkspaceID, params.Source, "schedule-recovery:"+original.ID.String(), params)
		if err != nil {
			var quotaErr *AutopilotQuotaExceededError
			if !errors.As(err, &quotaErr) {
				return run, noTask, err
			}
			reason, code, skip = quotaErr.Error(), dispatch.ReasonQuotaExceeded, true
		}
	}

	var task db.AgentTaskQueue
	if !skip {
		err := s.guardAutopilotProjectAccess(ctx, ap, &run, pgtype.UUID{})
		if err == nil {
			task, _, err = s.createAutopilotRunOnlyTask(ctx, ap, run, pgtype.UUID{})
		}
		if err != nil {
			var rejected *errDispatchSkipped
			if !errors.As(err, &rejected) {
				return run, noTask, err
			}
			reason, code, skip = rejected.reason, rejected.code, true
		}
	}

	var err error
	if skip {
		if !run.ID.Valid {
			params.Status = "skipped"
			run, err = s.Queries.CreateAutopilotRun(ctx, params)
			if err != nil {
				return run, noTask, err
			}
		}
		run, err = s.skipAutopilotRun(ctx, db.UpdateAutopilotRunSkippedParams{
			ID: run.ID, FailureReason: pgtype.Text{String: reason, Valid: true},
			ReasonCode: pgtype.Text{String: string(code), Valid: code != ""},
		})
	} else {
		run, err = s.Queries.UpdateAutopilotRunRunning(ctx, db.UpdateAutopilotRunRunningParams{ID: run.ID, TaskID: task.ID})
	}
	if err != nil {
		return run, noTask, err
	}
	return run, task, s.Queries.UpdateAutopilotLastRunAt(ctx, ap.ID)
}
