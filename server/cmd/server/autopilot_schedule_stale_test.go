package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/scheduler"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestAutopilotScheduleJobRecordsStaleSkipWithoutFabricatingRun(t *testing.T) {
	ctx := context.Background()
	var dbNow time.Time
	if err := testPool.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatalf("read db time: %v", err)
	}
	stale := dbNow.Add(-10 * time.Minute).UTC().Truncate(time.Minute)
	lastFired := stale.Add(-time.Hour)
	trigger, mgr, svc := setupAutopilotScheduleJob(t, fmt.Sprintf("%d * * * *", stale.Minute()))
	if _, err := testPool.Exec(ctx, `
		UPDATE autopilot_trigger
		   SET created_at = $2, last_fired_at = $2
		 WHERE id = $1
	`, trigger.ID, lastFired); err != nil {
		t.Fatalf("anchor stale schedule fixture: %v", err)
	}

	if err := mgr.RunOnce(ctx); err != nil {
		t.Fatalf("stale tick: %v", err)
	}

	var status, reason string
	var plannedAt time.Time
	if err := testPool.QueryRow(ctx, `
		SELECT status, result->>'skipped_reason', plan_time
		  FROM sys_cron_executions
		 WHERE job_name = $1 AND scope_kind = $2 AND scope_id = $3
	`, scheduler.JobNameAutopilotScheduleDispatch, scheduler.ScopeKindAutopilotTrigger,
		util.UUIDToString(trigger.ID)).Scan(&status, &reason, &plannedAt); err != nil {
		t.Fatalf("read stale audit: %v", err)
	}
	if status != "SUCCESS" || reason != "stale_schedule" || !plannedAt.Equal(stale) {
		t.Fatalf("stale audit = status %q reason %q plan %s, want SUCCESS/stale_schedule/%s",
			status, reason, plannedAt, stale)
	}

	var scheduledRuns int
	if err := testPool.QueryRow(ctx, `SELECT COUNT(*) FROM autopilot_run WHERE trigger_id = $1`, trigger.ID).Scan(&scheduledRuns); err != nil {
		t.Fatalf("count scheduled runs after stale skip: %v", err)
	}
	if scheduledRuns != 0 {
		t.Fatalf("stale skip fabricated %d scheduled runs", scheduledRuns)
	}

	var gotLastFired, gotNext time.Time
	if err := testPool.QueryRow(ctx, `SELECT last_fired_at, next_run_at FROM autopilot_trigger WHERE id = $1`, trigger.ID).Scan(&gotLastFired, &gotNext); err != nil {
		t.Fatalf("read display cursor: %v", err)
	}
	if !gotLastFired.Equal(lastFired) {
		t.Fatalf("last_fired_at moved from %s to %s without a dispatch", lastFired, gotLastFired)
	}
	if !gotNext.After(dbNow) {
		t.Fatalf("next_run_at = %s, want a future occurrence after %s", gotNext, dbNow)
	}

	// A manual run near the stale occurrence remains an independent, ordinary
	// dispatch; the stale audit does not consume or suppress its admission.
	queries := db.New(testPool)
	ap, err := queries.GetAutopilot(ctx, trigger.AutopilotID)
	if err != nil {
		t.Fatalf("load autopilot for manual control: %v", err)
	}
	manual, _, err := svc.DispatchAutopilotManual(ctx, ap, pgtype.UUID{}, nil, ap.CreatedByID)
	if err != nil || !manual.TaskID.Valid {
		t.Fatalf("manual control = %#v, %v; want a real independently admitted task", manual, err)
	}
	var manualRuns, allRuns int
	if err := testPool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE source = 'manual'), COUNT(*)
		  FROM autopilot_run WHERE autopilot_id = $1
	`, ap.ID).Scan(&manualRuns, &allRuns); err != nil {
		t.Fatalf("count manual control: %v", err)
	}
	if manualRuns != 1 || allRuns != 1 {
		t.Fatalf("runs after manual control = %d manual/%d total, want 1/1", manualRuns, allRuns)
	}
	var persistedLastFired time.Time
	if err := testPool.QueryRow(ctx, `SELECT last_fired_at FROM autopilot_trigger WHERE id = $1`, trigger.ID).Scan(&persistedLastFired); err != nil {
		t.Fatalf("re-read last_fired_at: %v", err)
	}
	if !persistedLastFired.Equal(lastFired) {
		t.Fatalf("manual control changed scheduled last_fired_at from %s to %s", lastFired, persistedLastFired)
	}
}

func TestAutopilotScheduleJobRetriesStaleCursorWriteFailure(t *testing.T) {
	ctx := context.Background()
	var dbNow time.Time
	if err := testPool.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		t.Fatalf("read db time: %v", err)
	}
	stale := dbNow.Add(-10 * time.Minute).UTC().Truncate(time.Minute)
	lastFired := stale.Add(-time.Hour)
	trigger, mgr, _ := setupAutopilotScheduleJob(t, fmt.Sprintf("%d * * * *", stale.Minute()))
	if _, err := testPool.Exec(ctx, `
		UPDATE autopilot_trigger
		   SET created_at = $2, last_fired_at = $2
		 WHERE id = $1
	`, trigger.ID, lastFired); err != nil {
		t.Fatalf("anchor stale schedule fixture: %v", err)
	}
	var nextRunBefore pgtype.Timestamptz
	if err := testPool.QueryRow(ctx, `SELECT next_run_at FROM autopilot_trigger WHERE id = $1`, trigger.ID).Scan(&nextRunBefore); err != nil {
		t.Fatalf("read initial display cursor: %v", err)
	}

	suffix := time.Now().UnixNano()
	functionName := fmt.Sprintf("test_stale_cursor_failure_%d", suffix)
	triggerName := fmt.Sprintf("test_stale_cursor_failure_%d", suffix)
	if _, err := testPool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected stale cursor write failure';
		END;
		$$;
	`, functionName)); err != nil {
		t.Fatalf("create stale cursor failure function: %v", err)
	}
	if err := testutil.ExecDDL(ctx, testPool, fmt.Sprintf(`
		CREATE TRIGGER %s
		BEFORE UPDATE OF next_run_at ON autopilot_trigger
		FOR EACH ROW
		WHEN (OLD.id = '%s'::uuid)
		EXECUTE FUNCTION %s();
	`, triggerName, util.UUIDToString(trigger.ID), functionName)); err != nil {
		t.Fatalf("create stale cursor failure trigger: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_ = testutil.ExecDDL(bg, testPool, fmt.Sprintf("DROP TRIGGER IF EXISTS %s ON autopilot_trigger", triggerName))
		_, _ = testPool.Exec(bg, fmt.Sprintf("DROP FUNCTION IF EXISTS %s()", functionName))
	})

	if err := mgr.RunOnce(ctx); err != nil {
		t.Fatalf("stale tick: %v", err)
	}

	var status, errorMessage string
	var attempt int
	var retryScheduled bool
	var plannedAt time.Time
	if err := testPool.QueryRow(ctx, `
		SELECT status, attempt, next_retry_at IS NOT NULL, plan_time, error_msg
		  FROM sys_cron_executions
		 WHERE job_name = $1 AND scope_kind = $2 AND scope_id = $3
	`, scheduler.JobNameAutopilotScheduleDispatch, scheduler.ScopeKindAutopilotTrigger,
		util.UUIDToString(trigger.ID)).Scan(&status, &attempt, &retryScheduled, &plannedAt, &errorMessage); err != nil {
		t.Fatalf("read failed stale audit: %v", err)
	}
	if status != "FAILED" || attempt != 1 || !retryScheduled || !plannedAt.Equal(stale) {
		t.Fatalf("stale audit = status %q attempt %d retry %v plan %s, want FAILED/1/true/%s",
			status, attempt, retryScheduled, plannedAt, stale)
	}
	if errorMessage == "" {
		t.Fatal("stale cursor failure must be retained in the scheduler audit")
	}

	var nextRunAfter pgtype.Timestamptz
	var gotLastFired time.Time
	if err := testPool.QueryRow(ctx, `
		SELECT next_run_at, last_fired_at FROM autopilot_trigger WHERE id = $1
	`, trigger.ID).Scan(&nextRunAfter, &gotLastFired); err != nil {
		t.Fatalf("read cursor after failed write: %v", err)
	}
	if nextRunAfter.Valid != nextRunBefore.Valid ||
		(nextRunAfter.Valid && !nextRunAfter.Time.Equal(nextRunBefore.Time)) {
		t.Fatalf("failed cursor write moved next_run_at from %s to %s", nextRunBefore.Time, nextRunAfter.Time)
	}
	if !gotLastFired.Equal(lastFired) {
		t.Fatalf("failed cursor write moved last_fired_at from %s to %s", lastFired, gotLastFired)
	}
}
