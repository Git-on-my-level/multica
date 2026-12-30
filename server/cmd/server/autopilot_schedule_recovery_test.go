package main

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/entitlement"
	"github.com/multica-ai/multica/server/internal/entitlement/entitlementtest"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/scheduler"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestAutopilotScheduleRecovery(t *testing.T) {
	ctx := context.Background()
	witness := taskfailure.AutopilotOverloadDiagnostic
	for _, name := range []string{
		"concurrent ticks recover once", "different provider error", "without runtime evidence",
		"newer active successor", "newer completed successor", "manual already active",
		"productive transcript", "productive result", "moved rule", "moved trigger", "moved agent settings", "moved MCP binding",
		"ambiguous rule revision", "unfenced original", "newer due normal plan",
		"expired failure", "quota rejection", "quota reservation", "ordinary success", "disabled",
		"ineligible backlog clears the batch",
	} {
		t.Run(name, func(t *testing.T) {
			fx := testutil.New(testPool, testWorkspaceID, testUserID)
			trigger, q, svc := seedColdStartTrigger(t, "0 0 1 1 *")
			svc.ScheduleRecoveryEnabled = name != "unfenced original"
			ap, err := q.GetAutopilot(ctx, trigger.AutopilotID)
			if err != nil {
				t.Fatal(err)
			}
			fx.Cleanup(t, "DELETE FROM autopilot_rule_version WHERE autopilot_id = $1", ap.ID)
			fx.Cleanup(t, "DELETE FROM agent_task_queue WHERE autopilot_run_id IN (SELECT id FROM autopilot_run WHERE autopilot_id = $1)", ap.ID)
			fx.Exec(t, "UPDATE agent_runtime SET last_seen_at = now() WHERE workspace_id = $1", ap.WorkspaceID)
			if err := service.RecordAutopilotRuleVersion(ctx, q, ap, "member", ap.CreatedByID); err != nil {
				t.Fatal(err)
			}
			var now time.Time
			fx.QueryRow(t, "SELECT clock_timestamp()").Scan(&now)
			plan := time.Date(now.UTC().Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
			var mcpServerID string
			if name == "moved MCP binding" {
				mcpServerID = fx.Insert(t, "workspace_mcp_server", testutil.Cols{
					"workspace_id": ap.WorkspaceID, "name": "recovery-tools",
					"config": `{"url":"https://original-tools.example.invalid"}`, "created_by": ap.CreatedByID,
				})
				if err := q.AddAgentMcpServer(ctx, db.AddAgentMcpServerParams{
					AgentID: ap.AssigneeID, ServerID: parseUUID(mcpServerID),
				}); err != nil {
					t.Fatal(err)
				}
				fx.Cleanup(t, "DELETE FROM agent_mcp_server WHERE server_id = $1", mcpServerID)
			}

			original, err := svc.DispatchAutopilotForPlan(ctx, ap, trigger.ID, "schedule", nil, plan)
			if err != nil || original == nil || !original.TaskID.Valid {
				t.Fatalf("dispatch original = %#v, %v", original, err)
			}
			if original.ScheduleRevision.Valid != svc.ScheduleRecoveryEnabled {
				t.Fatalf("unexpected dispatch revision %v", original.ScheduleRevision)
			}
			svc.ScheduleRecoveryEnabled = name != "disabled"

			fail := func(id pgtype.UUID, diagnostic string, evidence bool) {
				t.Helper()
				fx.Exec(t, "UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1", id)
				task, changed, err := svc.TaskSvc.FailTaskWithTransition(ctx, id, protocol.TaskFailRequest{
					Error:                          diagnostic,
					FailureReason:                  taskfailure.ReasonAgentProviderCapacityOrRateLimit.String(),
					AutopilotOverloadWithoutOutput: evidence,
				})
				if err != nil || !changed {
					t.Fatalf("report failed task: changed=%v, error=%v", changed, err)
				}
				svc.SyncRunFromTask(ctx, *task)
			}
			if name == "ordinary success" {
				fx.Exec(t, "UPDATE agent_task_queue SET status = 'completed', result = '{}'::jsonb WHERE id = $1", original.TaskID)
				task, err := q.GetAgentTask(ctx, original.TaskID)
				if err != nil {
					t.Fatal(err)
				}
				svc.SyncRunFromTask(ctx, task)
			} else {
				diagnostic := witness
				if name == "different provider error" {
					diagnostic = "provider.rate-limit: account quota exhausted"
				}
				fail(original.TaskID, diagnostic, name != "without runtime evidence")
			}

			newManager := func() *scheduler.Manager {
				t.Helper()
				job := scheduler.AutopilotScheduleDispatchJob(testPool, q, svc, 0)
				job.AfterPlans = svc.RecoverAutopilotSchedules
				mgr := scheduler.NewManager(testPool, scheduler.Options{})
				if err := mgr.Register(job); err != nil {
					t.Fatal(err)
				}
				return mgr
			}
			mgr := newManager()
			tick := func() {
				t.Helper()
				if err := mgr.RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			countRecoveries := func() int {
				t.Helper()
				return fx.Count(t, "SELECT count(*) FROM autopilot_run WHERE recovery_of_run_id = $1", original.ID)
			}
			if name == "concurrent ticks recover once" {
				tick()
				if countRecoveries() != 0 {
					t.Fatal("recovered before 60 seconds")
				}
			}
			fx.Exec(t, "UPDATE autopilot_run SET completed_at = now() - interval '61 seconds' WHERE id = $1", original.ID)
			switch name {
			case "newer active successor", "newer completed successor":
				status := "running"
				if name == "newer completed successor" {
					status = "completed"
				}
				fx.Insert(t, "autopilot_run", testutil.Cols{
					"autopilot_id": ap.ID, "trigger_id": trigger.ID, "source": "schedule",
					"status": status, "planned_at": plan.Add(time.Hour),
				})
			case "manual already active":
				manual, _, err := svc.DispatchAutopilotManual(ctx, ap, pgtype.UUID{}, nil, ap.CreatedByID)
				if err != nil || !manual.TaskID.Valid {
					t.Fatalf("dispatch manual = %#v, %v", manual, err)
				}
				fx.Exec(t, "UPDATE autopilot_run SET created_at = $1 WHERE id = $2", original.CreatedAt.Time.Add(-time.Minute), manual.ID)
			case "productive transcript":
				fx.Insert(t, "task_message", testutil.Cols{
					"task_id": original.TaskID, "seq": 1, "type": "tool_use", "tool": "issue.update",
				})
			case "productive result":
				fx.Exec(t, "UPDATE agent_task_queue SET result = jsonb_build_object('delivered',true) WHERE id = $1", original.TaskID)
			case "moved rule":
				fx.Exec(t, "UPDATE autopilot SET description = 'new instructions' WHERE id = $1", ap.ID)
				if err := service.RecordAutopilotRuleVersion(ctx, q, ap, "member", ap.CreatedByID); err != nil {
					t.Fatal(err)
				}
			case "moved trigger":
				fx.Exec(t, "UPDATE autopilot_trigger SET cron_expression = '0 0 2 1 *' WHERE id = $1", trigger.ID)
			case "moved agent settings":
				agent, err := q.GetAgent(ctx, ap.AssigneeID)
				if err != nil {
					t.Fatal(err)
				}
				fx.Cleanup(t, "UPDATE agent SET thinking_level = $1 WHERE id = $2", agent.ThinkingLevel, agent.ID)
				fx.Exec(t, "UPDATE agent SET thinking_level = 'high' WHERE id = $1", agent.ID)
				tick()
				if countRecoveries() != 0 {
					t.Fatal("recovery admitted changed agent execution settings")
				}
				// Reverting the change cannot revive a terminally suppressed candidate.
				fx.Exec(t, "UPDATE agent SET thinking_level = $1 WHERE id = $2", agent.ThinkingLevel, agent.ID)

			case "moved MCP binding":
				fx.Exec(t, "UPDATE workspace_mcp_server SET config = jsonb_build_object('url', 'https://other-tools.example.invalid') WHERE id = $1", mcpServerID)

			case "ambiguous rule revision":
				fx.Exec(t, `INSERT INTO autopilot_rule_version
					(autopilot_id, workspace_id, published_by_type, published_by_id, created_at)
					SELECT autopilot_id, workspace_id, published_by_type, published_by_id, created_at
					FROM autopilot_rule_version WHERE autopilot_id = $1`, ap.ID)
			case "newer due normal plan":
				newTrigger := fx.Insert(t, "autopilot_trigger", testutil.Cols{
					"autopilot_id": ap.ID, "kind": "schedule", "enabled": true,
					"cron_expression": "* * * * *", "timezone": "UTC",
					"created_by_type": "member", "created_by_id": ap.CreatedByID,
					"created_at": now.Add(-2 * time.Minute),
				})
				fx.Cleanup(t, "DELETE FROM sys_cron_executions WHERE scope_kind = $1 AND scope_id = $2",
					scheduler.ScopeKindAutopilotTrigger, newTrigger)
				// The newer plan wins even before another replica inserts its run.
				if err := svc.RecoverAutopilotSchedules(ctx, now); err != nil {
					t.Fatal(err)
				}
				if countRecoveries() != 0 {
					t.Fatal("recovery claimed before a newer due ordinary plan")
				}
				tick()
				if fx.Count(t, "SELECT count(*) FROM autopilot_run WHERE trigger_id = $1 AND recovery_of_run_id IS NULL", newTrigger) != 1 {
					t.Fatal("ordinary planner did not dispatch the due plan")
				}
			case "ineligible backlog clears the batch":
				blockedTrigger, _, _ := seedColdStartTrigger(t, "0 0 1 1 *")
				fx.Cleanup(t, "DELETE FROM agent_task_queue WHERE autopilot_run_id IN (SELECT id FROM autopilot_run WHERE autopilot_id = $1)", blockedTrigger.AutopilotID)
				fx.Exec(t, `WITH ids AS (
						SELECT gen_random_uuid() AS run_id, gen_random_uuid() AS task_id, n
						FROM generate_series(1, 32) n
					), runs AS (
						INSERT INTO autopilot_run (id, task_id, autopilot_id, trigger_id, source, status, planned_at,
							completed_at, schedule_revision, failure_reason)
						SELECT run_id, task_id, $1, $2, 'schedule', 'failed',
							$3::timestamptz + n * interval '1 second', now() - interval '2 minutes',
							'stale-revision', $4
						FROM ids RETURNING id, task_id
					)
					INSERT INTO agent_task_queue (id, autopilot_run_id, agent_id, runtime_id, status,
						error, failure_reason, autopilot_overload_without_output)
					SELECT runs.task_id, runs.id, a.id, a.runtime_id, 'failed', $4,
						'agent_error.provider_capacity_or_rate_limit', true
					FROM runs CROSS JOIN agent a WHERE a.id = $5`,
					blockedTrigger.AutopilotID, blockedTrigger.ID, plan, witness, ap.AssigneeID)
				tick()
				if countRecoveries() != 0 {
					t.Fatal("first tick exceeded its 32-candidate budget")
				}
				if got := fx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id = $1 AND schedule_recovery_suppressed",
					blockedTrigger.AutopilotID); got != 32 {
					t.Fatalf("terminally ineligible candidates removed from future batches = %d, want 32", got)
				}

			case "expired failure":
				fx.Exec(t, "UPDATE autopilot_run SET completed_at = now() - interval '16 minutes' WHERE id = $1", original.ID)
			case "quota rejection", "quota reservation":
				limit := 1
				if name == "quota rejection" {
					limit = 0
				}
				start, end := now.Add(-time.Hour), now.Add(time.Hour)
				policy := entitlementtest.New()
				policy.Set(uuid.UUID(ap.WorkspaceID.Bytes), entitlement.GateAutopilotRuns, entitlement.Decision{
					Gate: entitlement.Gate{Action: entitlement.ActionEnforce, Limit: &limit,
						PeriodStart: &start, PeriodEnd: &end, ResetAt: &end},
				})
				svc.Entitlements = policy
				fx.Cleanup(t, "DELETE FROM autopilot_quota_period WHERE workspace_id = $1 AND period_start = $2", ap.WorkspaceID, start)
				fx.Cleanup(t, "DELETE FROM autopilot_quota_reservation WHERE workspace_id = $1 AND period_start = $2", ap.WorkspaceID, start)
			}

			if name == "concurrent ticks recover once" {
				managers := []*scheduler.Manager{mgr, newManager()}
				start := make(chan struct{})
				var workers sync.WaitGroup
				for _, m := range managers {
					workers.Add(1)
					go func() {
						defer workers.Done()
						<-start
						if err := m.RunOnce(ctx); err != nil {
							t.Error(err)
						}
					}()
				}
				close(start)
				workers.Wait()
			} else {
				tick()
			}

			want := 0
			if name == "concurrent ticks recover once" || name == "quota rejection" || name == "quota reservation" ||
				name == "ineligible backlog clears the batch" {
				want = 1
			}
			if got := countRecoveries(); got != want {
				t.Fatalf("recovery children = %d, want %d", got, want)
			}
			if want == 0 {
				if name == "ordinary success" {
					got, err := q.GetAutopilotRun(ctx, original.ID)
					if err != nil || got.Status != "completed" {
						t.Fatalf("ordinary successful run = %s, %v", got.Status, err)
					}
				}
				return
			}

			resp := authRequest(t, http.MethodGet, fmt.Sprintf("/api/autopilots/%s/runs", ap.ID.String()), nil)
			if resp.StatusCode != http.StatusOK {
				resp.Body.Close()
				t.Fatalf("run list HTTP %d", resp.StatusCode)
			}
			var listing struct {
				Runs []handler.AutopilotRunResponse
			}
			readJSON(t, resp, &listing)
			if len(listing.Runs) != 2 {
				t.Fatalf("run list = %+v", listing.Runs)
			}
			recovery, failed := listing.Runs[0], listing.Runs[1]
			if recovery.RecoveryOfRunID == nil || *recovery.RecoveryOfRunID != original.ID.String() ||
				recovery.TriggerID == nil || *recovery.TriggerID != trigger.ID.String() || recovery.Source != "schedule" ||
				recovery.PlannedAt == nil || failed.PlannedAt == nil || *recovery.PlannedAt != *failed.PlannedAt ||
				failed.Status != "failed" || failed.FailureReason == nil || *failed.FailureReason != witness {
				t.Fatalf("recovery identity or original failure was lost: recovery=%+v original=%+v", recovery, failed)
			}
			canonical, err := q.GetAutopilotRunByTriggerAndPlanned(ctx, db.GetAutopilotRunByTriggerAndPlannedParams{
				TriggerID: trigger.ID, PlannedAt: original.PlannedAt,
			})
			if err != nil || canonical.ID != original.ID {
				t.Fatalf("ordinary occurrence lookup found %s, want original %s: %v", canonical.ID, original.ID, err)
			}

			if name == "concurrent ticks recover once" {
				queued, err := q.GetAutopilotRun(ctx, parseUUID(recovery.ID))
				if err != nil {
					t.Fatal(err)
				}
				agent, err := q.GetAgent(ctx, ap.AssigneeID)
				if err != nil {
					t.Fatal(err)
				}
				bindings, err := q.ListEnabledAgentMcpServers(ctx, agent.ID)
				if err != nil {
					t.Fatal(err)
				}
				if matches, err := svc.AutopilotScheduleRevisionMatches(ctx, queued, ap, agent, bindings); err != nil || !matches {
					t.Fatalf("unchanged claim revision matches = %v, %v", matches, err)
				}
				changedBindings := append(bindings, db.ListEnabledAgentMcpServersRow{
					Name: "new-tool", Config: []byte(`{"url":"https://new-tool.example.invalid"}`),
				})
				if matches, err := svc.AutopilotScheduleRevisionMatches(ctx, queued, ap, agent, changedBindings); err != nil || matches {
					t.Fatalf("changed claim tool bindings match = %v, %v", matches, err)
				}
				agent.ServiceTier = pgtype.Text{String: "fast", Valid: true}
				if matches, err := svc.AutopilotScheduleRevisionMatches(ctx, queued, ap, agent, bindings); err != nil || matches {
					t.Fatalf("changed claim revision matches = %v, %v", matches, err)
				}
			}

			if name == "quota rejection" {
				if recovery.Status != "skipped" || recovery.TaskID != nil || recovery.ReasonCode == nil || *recovery.ReasonCode != "quota_exceeded" {
					t.Fatalf("quota rejection = %+v", recovery)
				}
			} else {
				if recovery.TaskID == nil {
					t.Fatal("recovery has no task")
				}
				if got := fx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE autopilot_run_id = $1", recovery.ID); got != 1 {
					t.Fatalf("recovery tasks = %d", got)
				}
				task, err := q.GetAgentTask(ctx, parseUUID(*recovery.TaskID))
				if err != nil || task.OriginatorUserID != ap.CreatedByID || task.TriggerEvidenceRefID.String() != recovery.ID {
					t.Fatalf("recovery task attribution = %+v, %v", task, err)
				}
				if name == "quota reservation" {
					if got := fx.Count(t, `SELECT count(*) FROM autopilot_run r JOIN autopilot_quota_reservation q
						ON q.id = r.quota_reservation_id WHERE r.id = $1 AND q.state = 'reserved'`, recovery.ID); got != 1 {
						t.Fatal("recovery run and task committed without quota reservation")
					}
				} else {
					fail(task.ID, witness, true)
					fx.Exec(t, "UPDATE autopilot_run SET completed_at = now() - interval '61 seconds' WHERE id = $1", recovery.ID)
				}
			}
			tick()
			if got := fx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id = $1", ap.ID); got != 2 {
				t.Fatalf("second tick spent the recovery budget again: %d total runs", got)
			}
			if name == "concurrent ticks recover once" {
				// The existing trigger FK clears trigger_id in run history on deletion.
				if err := q.DeleteAutopilotTrigger(ctx, trigger.ID); err != nil {
					t.Fatalf("delete a trigger with recovery history: %v", err)
				}
				retained, err := q.GetAutopilotRun(ctx, parseUUID(recovery.ID))
				if err != nil || retained.RecoveryOfRunID != original.ID || !retained.RecoveryPlannedAt.Valid {
					t.Fatalf("recovery history after deletion = %+v, %v", retained, err)
				}
			}

		})
	}
}
