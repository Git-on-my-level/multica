package scheduler

import (
	"testing"
	"time"
)

func TestAutopilotPlansStaleOccurrenceOnceThenNextOrdinary(t *testing.T) {
	lastPlan := time.Date(2026, 9, 4, 15, 0, 0, 0, time.UTC)
	stale := time.Date(2026, 9, 4, 16, 0, 0, 0, time.UTC)
	now := stale.Add(maxAutopilotScheduleLateness + time.Second)

	plans := planAutopilotTrigger(t, "0 * * * *", lastPlan, now)
	if len(plans) != 1 || !plans[0].Equal(stale) {
		t.Fatalf("stale plans = %v, want [%s]", plans, stale.Format(time.RFC3339))
	}

	// Once the stale occurrence has a SUCCESS audit row with skipped_reason,
	// its plan_time anchors the next tick. There is no repeated skip and the
	// next ordinary occurrence remains eligible for exactly one dispatch.
	if plans := planAutopilotTrigger(t, "0 * * * *", stale, now); len(plans) != 0 {
		t.Fatalf("same stale occurrence must not be planned twice: %v", plans)
	}
	nextTick := stale.Add(time.Hour)
	if plans := planAutopilotTrigger(t, "0 * * * *", stale, nextTick); len(plans) != 1 || !plans[0].Equal(nextTick) {
		t.Fatalf("next ordinary plans = %v, want [%s]", plans, nextTick.Format(time.RFC3339))
	}
}

func TestAutopilotStaleSearchReturnsLatestMissWithoutEnumeratorOverflow(t *testing.T) {
	lastPlan := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	stale := time.Date(2026, 9, 4, 16, 0, 0, 0, time.UTC)
	now := stale.Add(10 * time.Minute)

	plans := planAutopilotTrigger(t, "0 * * * *", lastPlan, now)
	if len(plans) != 1 || !plans[0].Equal(stale) {
		t.Fatalf("stale plans = %v, want only latest miss [%s]", plans, stale.Format(time.RFC3339))
	}
}

func TestAdvancedNextRunNoFutureCron(t *testing.T) {
	now := time.Date(2026, 9, 4, 16, 0, 0, 0, time.UTC)
	next, ok := advancedNextRun("0 0 30 2 *", "UTC", now.Add(-time.Hour), now)
	if !ok {
		t.Fatal("valid cron with no future occurrence must not report a parse failure")
	}
	if !next.IsZero() {
		t.Fatalf("next = %s, want zero so next_run_at is stored as NULL", next)
	}
}
