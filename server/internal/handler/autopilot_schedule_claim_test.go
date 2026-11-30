package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestClaimTask_AutopilotScheduleOverloadEvidenceRequiresMatchingRevision(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	q := testHandler.Queries
	svc := service.NewAutopilotService(q, testPool, testHandler.Bus, testHandler.TaskService)
	svc.ScheduleRecoveryEnabled = true
	for _, tc := range []struct {
		name  string
		moved bool
	}{
		{name: "matching configuration"},
		{name: "configuration changed before claim", moved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimeID := dbfx.Runtime(t, "scheduled evidence "+tc.name)
			agentID := dbfx.Agent(t, "scheduled evidence "+tc.name, runtimeID)
			autopilotID := dbfx.Insert(t, "autopilot", testutil.Cols{
				"workspace_id": testWorkspaceID, "title": tc.name, "assignee_id": agentID, "assignee_type": "agent",
				"execution_mode": "run_only", "status": "active", "created_by_type": "member", "created_by_id": testUserID,
			})
			dbfx.Cleanup(t, "DELETE FROM autopilot_rule_version WHERE autopilot_id = $1", autopilotID)
			triggerID := dbfx.Insert(t, "autopilot_trigger", testutil.Cols{
				"autopilot_id": autopilotID, "kind": "schedule", "enabled": true, "cron_expression": "0 0 1 1 *",
				"timezone": "UTC", "created_by_type": "member", "created_by_id": testUserID,
			})
			ap, err := q.GetAutopilot(ctx, parseUUID(autopilotID))
			if err != nil {
				t.Fatal(err)
			}
			if err := service.RecordAutopilotRuleVersion(ctx, q, ap, "member", ap.CreatedByID); err != nil {
				t.Fatal(err)
			}
			run, err := svc.DispatchAutopilotForPlan(ctx, ap, parseUUID(triggerID), "schedule", nil,
				time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
			if err != nil || run == nil || !run.TaskID.Valid || !run.ScheduleRevision.Valid {
				t.Fatalf("scheduled original = %+v, %v", run, err)
			}
			dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE id = $1", run.TaskID)
			if tc.moved {
				dbfx.Exec(t, "UPDATE agent SET instructions = 'new instructions' WHERE id = $1", agentID)
			}

			req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+"/claim", nil)
			req = withURLParam(req, "runtimeId", runtimeID)
			var response struct {
				Task *AgentTaskResponse `json:"task"`
			}
			testutil.Call(t, testHandler.ClaimTaskByRuntime, req).Want(http.StatusOK).JSON(&response)
			if task := response.Task; task == nil || task.ID != run.TaskID.String() || task.AutopilotObserveOverload == tc.moved {
				t.Fatalf("claimed original = %+v, want overload evidence requested=%v", task, !tc.moved)
			}
		})
	}
}
