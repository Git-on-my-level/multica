package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	DefaultHeadroomBacklogLabel = "quota-harvest"
	// HeadroomBacklogMaxPerCycle is the ceiling no configuration can raise.
	HeadroomBacklogMaxPerCycle = 5

	headroomBacklogScanLimit = 50
)

// HeadroomBacklogPull starts parked issues on pooled agents whose runtimes have
// subscription quota to spare. It keeps no state: each cycle derives its
// choices from issue labels, the task queue and daemon-reported headroom.
type HeadroomBacklogPull struct {
	Tasks *TaskService
	// Label opts an issue in. Nothing else about an issue does.
	Label       string
	MaxPerCycle int
	// DryRun reports the choices without writing anything.
	DryRun bool
}

type HeadroomBacklogPick struct {
	IssueID string `json:"issue_id"`
	AgentID string `json:"agent_id"`
	// RuntimeID is the runtime whose headroom justified the pick. Any runtime
	// in the pool may claim the resulting task.
	RuntimeID string `json:"runtime_id"`
}

// Run performs one cycle and returns what it started, or would have started.
func (p HeadroomBacklogPull) Run(ctx context.Context) ([]HeadroomBacklogPick, error) {
	limit := min(p.MaxPerCycle, HeadroomBacklogMaxPerCycle)
	picks := []HeadroomBacklogPick{}
	if p.Label == "" || limit < 1 {
		return picks, nil
	}
	candidates, err := p.Tasks.Queries.ListHeadroomBacklogCandidates(ctx, db.ListHeadroomBacklogCandidatesParams{
		LabelName: p.Label, MaxCandidates: headroomBacklogScanLimit,
	})
	if err != nil {
		return picks, fmt.Errorf("list backlog candidates: %w", err)
	}
	// One pick per runtime and cycle: its headroom is a snapshot that does not
	// yet include the run this cycle starts.
	usedRuntimes := make(map[pgtype.UUID]bool)
	for _, c := range candidates {
		if len(picks) == limit {
			break
		}
		runtimes, err := p.Tasks.Queries.ListPoolRuntimesWithQuota(ctx, db.ListPoolRuntimesWithQuotaParams{
			AgentID: c.AgentID, RuntimeStaleSecs: RuntimeClaimFreshnessSeconds,
			ExcludedRuntimeIds: []string{}, ExcludedAccounts: []string{},
		})
		if err != nil {
			return picks, fmt.Errorf("list pool runtimes: %w", err)
		}
		var runtimeID pgtype.UUID
		for _, rt := range runtimes {
			if !usedRuntimes[rt.ID] && hasSpareQuota(rt.Headroom) {
				runtimeID = rt.ID
				break
			}
		}
		if !runtimeID.Valid {
			continue
		}
		if !p.DryRun {
			started, err := p.start(ctx, c)
			if err != nil {
				slog.Warn("headroom backlog pull: issue not started",
					"issue_id", util.UUIDToString(c.ID), "agent_id", util.UUIDToString(c.AgentID), "error", err)
				continue
			}
			if !started {
				continue
			}
		}
		usedRuntimes[runtimeID] = true
		picks = append(picks, HeadroomBacklogPick{
			IssueID: util.UUIDToString(c.ID), AgentID: util.UUIDToString(c.AgentID), RuntimeID: util.UUIDToString(runtimeID),
		})
	}
	return picks, nil
}

// hasSpareQuota requires a positive report. Claims admit a runtime that reports
// nothing; work nobody is waiting for should not spend an unknown quota.
func hasSpareQuota(raw []byte) bool {
	h := ParseRuntimeHeadroom(raw)
	return h != nil && h.Admitting && h.QuotaAdmitting != nil && *h.QuotaAdmitting &&
		(h.MaxTasks == 0 || h.ActiveTasks < h.MaxTasks)
}

// start moves the issue to todo and queues its run in one transaction, so an
// issue never leaves the backlog without a run.
func (p HeadroomBacklogPull) start(ctx context.Context, c db.ListHeadroomBacklogCandidatesRow) (bool, error) {
	s := p.Tasks
	if s.TxStarter == nil {
		return false, errors.New("transaction starter is required")
	}
	var issue db.Issue
	var task db.AgentTaskQueue
	var activity wakeupActivity
	err := s.runInTx(ctx, func(q *db.Queries) error {
		// Same order as ordinary admission and workspace teardown: workspace,
		// agent, admission lock, then the issue row.
		if _, err := q.LockWorkspaceForChatSessionCreate(ctx, c.WorkspaceID); err != nil {
			return err
		}
		if _, err := q.LockAgentForTaskEnqueue(ctx, c.AgentID); err != nil {
			return err
		}
		if err := q.LockIssueTaskAdmission(ctx, db.LockIssueTaskAdmissionParams{IssueID: c.ID, AgentID: c.AgentID}); err != nil {
			return err
		}
		if _, err := q.LockHeadroomBacklogIssue(ctx, db.LockHeadroomBacklogIssueParams{
			ID: c.ID, WorkspaceID: c.WorkspaceID, AgentID: c.AgentID, LabelName: p.Label,
		}); err != nil {
			return err
		}
		var err error
		if issue, err = q.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{
			ID: c.ID, WorkspaceID: c.WorkspaceID, Status: issuestatus.Todo,
		}); err != nil {
			return err
		}
		details, err := json.Marshal(map[string]any{
			"from": issuestatus.Backlog, "to": issuestatus.Todo, "source": "headroom_backlog_pull", "label": p.Label,
		})
		if err != nil {
			return err
		}
		row, err := q.CreateActivity(ctx, db.CreateActivityParams{
			ID: dbid.NewV7(), WorkspaceID: c.WorkspaceID, IssueID: c.ID,
			ActorType: util.StrToText("system"), Action: "status_changed", Details: details,
		})
		if err != nil {
			return err
		}
		activity = wakeupActivity{row: row, actorType: "system", details: details}
		// The nested service has no transaction starter or subscribers, so the
		// enqueue joins this transaction and announces nothing before it commits.
		writer := NewTaskService(q, nil, nil, events.New())
		writer.FeatureFlags, writer.Composio = s.FeatureFlags, s.Composio
		task, err = writer.EnqueueTaskForIssue(ctx, issue)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if s.Bus != nil {
		s.broadcastIssueUpdated(ctx, issue, issuestatus.Backlog)
		(&IssueWakeupService{Tasks: s}).publishWakeupActivities(activity)
		s.broadcastTaskEvent(ctx, protocol.EventTaskQueued, task)
	}
	s.NotifyTaskEnqueued(ctx, task)
	return true, nil
}
