package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/entitlement"
	"github.com/multica-ai/multica/server/internal/entitlement/entitlementtest"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestScheduledRunOnlyCoalescing(t *testing.T) {
	for _, name := range []string{"replace queued", "legacy backlog", "out of order", "concurrent plans", "claim wins", "started and unrelated", "quota release", "quota blocks replacement", "replacement rollback"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			trigger, q, svc := seedColdStartTrigger(t, "*/5 * * * *")
			ap, err := q.GetAutopilot(ctx, trigger.AutopilotID)
			if err != nil {
				t.Fatal(err)
			}
			fx := testutil.New(testPool, testWorkspaceID, testUserID)
			fx.Cleanup(t, "DELETE FROM agent_task_queue WHERE autopilot_run_id IN (SELECT id FROM autopilot_run WHERE autopilot_id = $1)", ap.ID)
			fx.Exec(t, "UPDATE agent_runtime SET last_seen_at = now() WHERE workspace_id = $1", ap.WorkspaceID)
			plan := time.Now().UTC().Truncate(time.Second)
			older, newer := plan.Add(-5*time.Minute), plan.Add(5*time.Minute)
			if name == "quota release" || name == "quota blocks replacement" {
				limit := 2
				if name == "quota blocks replacement" {
					limit = 1
				}
				start, end := plan.Add(-time.Hour), plan.Add(time.Hour)
				policy := entitlementtest.New()
				policy.Set(uuid.UUID(ap.WorkspaceID.Bytes), entitlement.GateAutopilotRuns, entitlement.Decision{
					Gate: entitlement.Gate{Action: entitlement.ActionEnforce, Limit: &limit,
						PeriodStart: &start, PeriodEnd: &end, ResetAt: &end},
				})
				svc.Entitlements = policy
				fx.Cleanup(t, "DELETE FROM autopilot_quota_period WHERE workspace_id = $1 AND period_start = $2", ap.WorkspaceID, start)
				fx.Cleanup(t, "DELETE FROM autopilot_quota_reservation WHERE workspace_id = $1 AND period_start = $2", ap.WorkspaceID, start)
			}
			dispatch := func(id pgtype.UUID, at time.Time) *db.AutopilotRun {
				t.Helper()
				run, err := svc.DispatchAutopilotForPlan(ctx, ap, id, "schedule", nil, at)
				if err != nil || run == nil {
					t.Fatalf("dispatch at %s = %v, %v", at, run, err)
				}
				return run
			}
			assertTask := func(id pgtype.UUID, status string) db.AgentTaskQueue {
				t.Helper()
				task, err := q.GetAgentTask(ctx, id)
				if err != nil || task.Status != status {
					t.Fatalf("task %s status = %q, %v, want %q", id, task.Status, err, status)
				}
				return task
			}
			assertSkipped := func(id pgtype.UUID) {
				t.Helper()
				run, err := q.GetAutopilotRun(ctx, id)
				if err != nil || run.Status != "skipped" || run.ReasonCode.String != "schedule_coalesced" {
					t.Fatalf("run %s = %q (%q), %v, want skipped (schedule_coalesced)", id, run.Status, run.ReasonCode.String, err)
				}
			}

			first := dispatch(trigger.ID, plan)
			assertTask(first.TaskID, "queued")
			var historical *db.AutopilotRun
			var started, unrelated, manual *db.AutopilotRun
			switch name {
			case "out of order":
				old := dispatch(trigger.ID, older)
				assertSkipped(old.ID)
				if old.TaskID.Valid || dispatch(trigger.ID, older).ID != old.ID {
					t.Fatal("older plan enqueued work or lost exact-occurrence identity")
				}
				assertTask(first.TaskID, "queued")
				return
			case "concurrent plans":
				var wg sync.WaitGroup
				start := make(chan struct{})
				for _, at := range []time.Time{older, newer, newer} {
					wg.Add(1)
					go func(at time.Time) {
						defer wg.Done()
						<-start
						if _, err := svc.DispatchAutopilotForPlan(ctx, ap, trigger.ID, "schedule", nil, at); err != nil {
							t.Error(err)
						}
					}(at)
				}
				close(start)
				wg.Wait()
				latest := dispatch(trigger.ID, newer)
				assertTask(latest.TaskID, "queued")
				assertSkipped(first.ID)
				if n := fx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id = $1", ap.ID); n != 3 {
					t.Fatalf("expected exactly three distinct run records, got %d", n)
				}
				return
			case "legacy backlog":
				// Seed the second queued row via the ordinary non-plan entry point,
				// then backfill the occurrence as an older server would have written it.
				historical, err = svc.DispatchAutopilot(ctx, ap, trigger.ID, "schedule", nil)
				if err != nil || historical == nil || !historical.TaskID.Valid {
					t.Fatalf("seed older occurrence: %v, %v", historical, err)
				}
				fx.Exec(t, "UPDATE autopilot_run SET planned_at = $1 WHERE id = $2", older, historical.ID)
			case "claim wins":
				tx, err := testPool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				// Hold the real claim lock across the competing admission's cancellation.
				firstTask := assertTask(first.TaskID, "queued")
				fx.Exec(t, "UPDATE agent_task_queue SET priority = 1000 WHERE id = $1", first.TaskID)
				claimed, err := q.WithTx(tx).ClaimAgentTask(ctx, db.ClaimAgentTaskParams{
					AgentID: firstTask.AgentID, RuntimeID: firstTask.RuntimeID,
					PrepareLeaseSecs: 60,
				})
				if err != nil || claimed.ID != first.TaskID {
					t.Fatalf("claim = %s, %v, want %s", claimed.ID, err, first.TaskID)
				}
				claimPID := tx.Conn().PgConn().PID()
				finished := make(chan error, 1)
				go func() {
					_, err := svc.DispatchAutopilotForPlan(ctx, ap, trigger.ID, "schedule", nil, newer)
					finished <- err
				}()
				for {
					var blocked bool
					err := testPool.QueryRow(ctx, `SELECT EXISTS (
						SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database() AND $1::integer = ANY(pg_blocking_pids(pid))
					)`, int32(claimPID)).Scan(&blocked)
					if err != nil {
						t.Fatal(err)
					}
					if blocked {
						break
					}
					select {
					case err := <-finished:
						t.Fatalf("replacement finished before claim/cancel race: %v", err)
					case <-time.After(10 * time.Millisecond):
					}
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
				assertTask(first.TaskID, "dispatched")
				assertTask(dispatch(trigger.ID, newer).TaskID, "queued")
				if got := fx.Count(t, `SELECT count(*) FROM agent_task_queue t JOIN autopilot_run r ON r.id = t.autopilot_run_id
					WHERE r.autopilot_id = $1 AND t.status IN ('dispatched', 'running')`, ap.ID); got != 1 {
					t.Fatalf("active execution count = %d, want 1", got)
				}
				return
			case "started and unrelated":
				started = first
				fx.Exec(t, "UPDATE agent_task_queue SET status = 'running', started_at = now() WHERE id = $1", started.TaskID)
				first = dispatch(trigger.ID, older)
				other, err := q.CreateAutopilotTrigger(ctx, db.CreateAutopilotTriggerParams{
					AutopilotID: ap.ID, Kind: "schedule", Enabled: true, CronExpression: trigger.CronExpression,
					Timezone: trigger.Timezone, CreatedByType: trigger.CreatedByType, CreatedByID: trigger.CreatedByID,
				})
				if err != nil {
					t.Fatal(err)
				}
				unrelated = dispatch(other.ID, plan)
				manual, err = svc.DispatchAutopilot(ctx, ap, trigger.ID, "manual", nil)
				if err != nil || manual == nil || !manual.TaskID.Valid {
					t.Fatalf("seed manual run: %v, %v", manual, err)
				}
			case "quota blocks replacement":
				rejected := dispatch(trigger.ID, newer)
				if rejected.Status != "skipped" || rejected.ReasonCode.String != "quota_exceeded" || rejected.TaskID.Valid {
					t.Fatalf("quota rejection = %q (%q), task = %s", rejected.Status, rejected.ReasonCode.String, rejected.TaskID)
				}
				assertTask(first.TaskID, "queued")
				return
			case "replacement rollback":
				// Reject the next task insert while keeping the old row and run valid.
				fx.Exec(t, fmt.Sprintf(`CREATE FUNCTION test_reject_coalescing_task() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN
						IF EXISTS (SELECT 1 FROM autopilot_run WHERE id = NEW.autopilot_run_id AND autopilot_id = '%s') THEN
							RAISE EXCEPTION 'test rejects replacement task';
						END IF;
						RETURN NEW;
					END $$`, ap.ID.String()))
				fx.Cleanup(t, "DROP FUNCTION test_reject_coalescing_task()")
				if err := testutil.ExecDDL(ctx, testPool, "CREATE TRIGGER test_reject_coalescing_task BEFORE INSERT ON agent_task_queue FOR EACH ROW EXECUTE FUNCTION test_reject_coalescing_task()"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_ = testutil.ExecDDL(context.Background(), testPool, "DROP TRIGGER IF EXISTS test_reject_coalescing_task ON agent_task_queue")
				})
				if _, err := svc.DispatchAutopilotForPlan(ctx, ap, trigger.ID, "schedule", nil, newer); err == nil {
					t.Fatal("expected replacement error")
				}
				assertTask(first.TaskID, "queued")
				if got := fx.Count(t, "SELECT count(*) FROM autopilot_run WHERE autopilot_id = $1 AND planned_at = $2", ap.ID, newer); got != 0 {
					t.Fatalf("failed replacement left %d run rows", got)
				}
				return
			}

			registerAutopilotListeners(svc.Bus, svc)
			var cancelEvents, startEvents, skippedEvents int
			svc.Bus.Subscribe(protocol.EventTaskCancelled, func(event events.Event) {
				if event.TaskID == first.TaskID.String() {
					cancelEvents++
					assertTask(first.TaskID, "cancelled")
					assertSkipped(first.ID)
				}
			})
			svc.Bus.Subscribe(protocol.EventAutopilotRunStart, func(event events.Event) {
				if event.Payload.(map[string]any)["autopilot_id"] == ap.ID.String() {
					startEvents++
					if got := fx.Count(t, `SELECT count(*) FROM autopilot_run
						WHERE autopilot_id = $1 AND planned_at = $2 AND task_id IS NOT NULL`, ap.ID, newer); got != 1 {
						t.Errorf("run start event arrived before replacement task linkage committed")
					}
				}
			})
			svc.Bus.Subscribe(protocol.EventAutopilotRunDone, func(event events.Event) {
				payload := event.Payload.(map[string]any)
				if payload["run_id"] == first.ID.String() && payload["status"] == "skipped" {
					skippedEvents++
				}
			})
			latest := dispatch(trigger.ID, newer)
			latestTask := assertTask(latest.TaskID, "queued")
			cancelled := assertTask(first.TaskID, "cancelled")
			assertSkipped(first.ID)
			svc.SyncRunFromTask(ctx, cancelled)
			assertSkipped(first.ID)
			if startEvents != 1 || cancelEvents != 1 || skippedEvents != 1 {
				t.Fatalf("start events = %d, cancel events = %d, skip events = %d, want 1 each", startEvents, cancelEvents, skippedEvents)
			}
			if historical != nil {
				assertTask(historical.TaskID, "cancelled")
				assertSkipped(historical.ID)
			}
			if started != nil {
				assertTask(started.TaskID, "running")
				assertTask(unrelated.TaskID, "queued")
				assertTask(manual.TaskID, "queued")
			}
			if got := fx.Count(t, `SELECT count(*) FROM agent_task_queue t JOIN autopilot_run r ON r.task_id = t.id
				WHERE r.trigger_id = $1 AND r.source = 'schedule' AND t.status = 'queued'`, trigger.ID); got != 1 {
				t.Fatalf("same-trigger scheduled queued tasks = %d, want 1", got)
			}
			if name == "replace queued" {
				// Give the cancelled task first priority to prove it cannot be
				// delivered again even when a claim follows the replacement.
				fx.Exec(t, "UPDATE agent_task_queue SET priority = 1000 WHERE id = $1", first.TaskID)
				fx.Exec(t, "UPDATE agent_task_queue SET priority = 999 WHERE id = $1", latest.TaskID)
				claimed, err := q.ClaimAgentTask(ctx, db.ClaimAgentTaskParams{
					AgentID: latestTask.AgentID, RuntimeID: latestTask.RuntimeID,
					PrepareLeaseSecs: 60,
				})
				if err != nil || claimed.ID != latest.TaskID {
					t.Fatalf("claim = %s, %v, want %s", claimed.ID, err, latest.TaskID)
				}
				task, err := svc.TaskSvc.StartTask(ctx, latest.TaskID)
				if err != nil || task.Status != "running" || !task.StartedAt.Valid {
					t.Fatalf("latest task did not start: %v, %v", task, err)
				}
			}
			if name == "quota release" {
				for id, want := range map[pgtype.UUID]string{first.QuotaReservationID: "released", latest.QuotaReservationID: "reserved"} {
					var got string
					fx.QueryRow(t, "SELECT state FROM autopilot_quota_reservation WHERE id = $1", id).Scan(&got)
					if got != want {
						t.Fatalf("reservation %s = %q, want %q", id, got, want)
					}
				}
			}
		})
	}
}
