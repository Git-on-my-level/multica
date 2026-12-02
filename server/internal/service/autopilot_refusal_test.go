package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestRunOnlyAutopilotPausesAfterCodexSafetyRefusal(t *testing.T) {
	for _, tc := range []struct {
		name       string
		diagnostic string
		reason     string
		wantStatus string
	}{
		{name: "flagged content refusal", diagnostic: taskfailure.CodexSafetyRefusalFlaggedDiagnostic, reason: taskfailure.ReasonCodexSafetyRefusal.String(), wantStatus: "paused"},
		{name: "original refusal", diagnostic: taskfailure.CodexSafetyRefusalDiagnostic, reason: taskfailure.ReasonCodexSafetyRefusal.String(), wantStatus: "paused"},
		{name: "untyped diagnostic", diagnostic: taskfailure.CodexSafetyRefusalFlaggedDiagnostic, reason: taskfailure.ReasonAgentUnknown.String(), wantStatus: "active"},
		{name: "transient provider failure", diagnostic: "API Error: 503 service unavailable", reason: taskfailure.ReasonAgentProviderServerError.String(), wantStatus: "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool := newResolveOriginatorPool(t)
			queries := db.New(pool)
			bootstrap := testutil.New(pool, "", "")
			suffix := time.Now().UnixNano()
			user := bootstrap.User(t, "Refusal autopilot owner", fmt.Sprintf("refusal-autopilot-%d@example.com", suffix))
			workspace := bootstrap.Workspace(t, "Refusal autopilot", fmt.Sprintf("refusal-autopilot-%d", suffix))
			fixture := testutil.New(pool, workspace, user)
			fixture.Member(t, workspace, user, "owner")
			runtime := fixture.Runtime(t, "refusal runtime")
			agent := fixture.Agent(t, "Refusal agent", runtime)
			issue := fixture.Issue(t, "refusal regression")
			autopilotID := fixture.Insert(t, "autopilot", testutil.Cols{
				"workspace_id": workspace, "title": "refusal schedule", "assignee_type": "agent", "assignee_id": agent,
				"status": "active", "execution_mode": "run_only", "created_by_type": "member", "created_by_id": user,
			})
			runID := fixture.Insert(t, "autopilot_run", testutil.Cols{
				"autopilot_id": autopilotID, "source": "schedule", "status": "running",
			})
			taskID := fixture.Task(t, agent, testutil.Cols{
				"runtime_id": runtime, "issue_id": issue, "autopilot_run_id": runID, "status": "failed",
				"error": tc.diagnostic, "failure_reason": tc.reason,
			})
			task, err := queries.GetAgentTask(ctx, util.MustParseUUID(taskID))
			if err != nil {
				t.Fatalf("load failed task: %v", err)
			}

			service := &AutopilotService{Queries: queries, Bus: events.New()}
			service.SyncRunFromTask(ctx, task)
			autopilot, err := queries.GetAutopilot(ctx, util.MustParseUUID(autopilotID))
			if err != nil {
				t.Fatalf("reload autopilot: %v", err)
			}
			if autopilot.Status != tc.wantStatus {
				t.Fatalf("autopilot status = %q, want %q", autopilot.Status, tc.wantStatus)
			}
			run, err := queries.GetAutopilotRun(ctx, util.MustParseUUID(runID))
			if err != nil {
				t.Fatalf("reload run: %v", err)
			}
			if run.Status != "failed" || run.FailureReason.String != tc.diagnostic {
				t.Fatalf("terminal outcome changed: status=%q reason=%q", run.Status, run.FailureReason.String)
			}
		})
	}
}

func TestCreateIssueAutopilotPausesAfterCodexSafetyRefusal(t *testing.T) {
	ctx := context.Background()
	pool := newResolveOriginatorPool(t)
	queries := db.New(pool)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	user := bootstrap.User(t, "Refusal autopilot owner", fmt.Sprintf("refusal-create-issue-%d@example.com", suffix))
	workspace := bootstrap.Workspace(t, "Refusal create-issue autopilot", fmt.Sprintf("refusal-create-issue-%d", suffix))
	fixture := testutil.New(pool, workspace, user)
	fixture.Member(t, workspace, user, "owner")
	runtime := fixture.Runtime(t, "refusal runtime")
	agent := fixture.Agent(t, "Refusal agent", runtime)
	autopilotID := fixture.Insert(t, "autopilot", testutil.Cols{
		"workspace_id": workspace, "title": "refusal schedule", "assignee_type": "agent", "assignee_id": agent,
		"status": "active", "execution_mode": "create_issue", "created_by_type": "member", "created_by_id": user,
	})
	issue := fixture.Issue(t, "refusal create-issue regression", testutil.Cols{
		"assignee_type": "agent", "assignee_id": agent,
		"origin_type": "autopilot", "origin_id": autopilotID,
	})
	diagnostic := taskfailure.CodexSafetyRefusalDiagnostic
	taskID := fixture.Task(t, agent, testutil.Cols{
		"runtime_id": runtime, "issue_id": issue, "status": "failed",
		"error": diagnostic, "failure_reason": taskfailure.ReasonCodexSafetyRefusal.String(),
	})
	runID := fixture.Insert(t, "autopilot_run", testutil.Cols{
		"autopilot_id": autopilotID, "source": "schedule", "status": "issue_created",
		"issue_id": issue, "task_id": taskID,
	})

	task, err := queries.GetAgentTask(ctx, util.MustParseUUID(taskID))
	if err != nil {
		t.Fatalf("load failed task: %v", err)
	}
	if task.AutopilotRunID.Valid {
		t.Fatal("create_issue task unexpectedly has a direct autopilot run link")
	}

	service := &AutopilotService{Queries: queries, Bus: events.New()}
	service.SyncRunFromLinkedIssueTask(ctx, task)

	autopilot, err := queries.GetAutopilot(ctx, util.MustParseUUID(autopilotID))
	if err != nil {
		t.Fatalf("reload autopilot: %v", err)
	}
	if autopilot.Status != "paused" {
		t.Fatalf("autopilot status = %q, want paused", autopilot.Status)
	}
	run, err := queries.GetAutopilotRun(ctx, util.MustParseUUID(runID))
	if err != nil {
		t.Fatalf("reload autopilot run: %v", err)
	}
	if run.Status != "failed" || run.FailureReason.String != diagnostic {
		t.Fatalf("terminal outcome changed: status=%q reason=%q", run.Status, run.FailureReason.String)
	}
	refusedTask, err := queries.GetAgentTask(ctx, util.MustParseUUID(taskID))
	if err != nil {
		t.Fatalf("reload refused task: %v", err)
	}
	if refusedTask.Status != "failed" || refusedTask.Error.String != diagnostic ||
		refusedTask.FailureReason.String != taskfailure.ReasonCodexSafetyRefusal.String() {
		t.Fatalf("original refusal changed: status=%q error=%q failure_reason=%q",
			refusedTask.Status, refusedTask.Error.String, refusedTask.FailureReason.String)
	}
}
