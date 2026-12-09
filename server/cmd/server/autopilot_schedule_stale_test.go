package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/scheduler"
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
