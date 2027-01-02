package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/util"
)

func TestTimerWakeupDefersWhileIssueBlocked(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	w := wakeCreate(t, f, s, issue, WakeupInput{
		AgentID: agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60, Instruction: "Check again",
	})
	wakeSetStatus(t, f, issue, "blocked")
	deferred := wakeTick(t, f, s, w.ID)
	if !deferred.Enabled || !deferred.NextFireAt.Valid || !deferred.NextFireAt.Time.After(time.Now()) || wakeRuns(t, f, w.ID) != 0 {
		t.Fatalf("blocked timer was not deferred: enabled=%t next=%+v runs=%d", deferred.Enabled, deferred.NextFireAt, wakeRuns(t, f, w.ID))
	}
	// The hold shows on the rule and once in the timeline, however long it lasts.
	wakeTick(t, f, s, w.ID)
	deferred = wakeTick(t, f, s, w.ID)
	holds := func() int {
		return f.Count(t, "SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action=$2 AND details->>'reason'=$3 AND details->'wakeup'->>'id'=$4",
			issue, wakeupActivityPaused, wakeupReasonBlocked, util.UUIDToString(w.ID))
	}
	if deferred.LastError != wakeupHeldBlocked || holds() != 1 {
		t.Fatalf("the hold is not visible once: last_error=%q entries=%d", deferred.LastError.String, holds())
	}
	wakeSetStatus(t, f, issue, "in_progress")
	fired := wakeTick(t, f, s, w.ID)
	if fired.FireCount != 1 || wakeRuns(t, f, w.ID) != 1 || fired.LastError.Valid {
		t.Fatalf("unblocked timer did not fire: fire_count=%d runs=%d last_error=%q", fired.FireCount, wakeRuns(t, f, w.ID), fired.LastError.String)
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE issue_id=$1", issue)
	wakeSetStatus(t, f, issue, "blocked")
	wakeTick(t, f, s, w.ID)
	if holds() != 2 {
		t.Fatalf("a second hold has %d entries in total, want 2", holds())
	}
}

func TestTimerOnlyWakeupLimitedToOnePerAgentAndIssueEveryTwoHours(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	first := wakeCreate(t, f, s, issue, WakeupInput{
		AgentID: agent, Kind: "at", AfterSeconds: 60, Instruction: "First timer",
	})
	wakeTick(t, f, s, first.ID)
	firstTask, err := f.q.FindPendingWakeupTask(context.Background(), util.UUIDToString(first.ID))
	if err != nil {
		t.Fatal(err)
	}
	var timerOnly bool
	if err = jsonUnmarshalField(firstTask.Context, "wakeup_timer_only", &timerOnly); err != nil || !timerOnly {
		t.Fatalf("first timer task marker = %t, error = %v", timerOnly, err)
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", firstTask.ID)

	second := wakeCreate(t, f, s, issue, WakeupInput{
		AgentID: agent, Kind: "at", AfterSeconds: 60, Instruction: "Second timer",
	})
	deferred := wakeTick(t, f, s, second.ID)
	if wakeRuns(t, f, second.ID) != 0 || !deferred.Enabled || !deferred.NextFireAt.Valid || !deferred.NextFireAt.Time.After(time.Now()) {
		t.Fatalf("second timer did not defer: enabled=%t next=%+v runs=%d", deferred.Enabled, deferred.NextFireAt, wakeRuns(t, f, second.ID))
	}

	// Age the first task beyond the cap and make the deferred receipt due again.
	f.Exec(t, "UPDATE agent_task_queue SET created_at=now()-interval '2 hours 1 second' WHERE id=$1", firstTask.ID)
	fired := wakeTick(t, f, s, second.ID)
	if fired.FireCount != 1 || wakeRuns(t, f, second.ID) != 1 {
		t.Fatalf("timer did not fire after the two-hour window: fire_count=%d runs=%d", fired.FireCount, wakeRuns(t, f, second.ID))
	}
}

// A timer held by the two-hour limit ends without a run when its deadline comes
// first. The rule and the timeline say why.
func TestTimerDroppedAtRateLimitedDeadlineIsVisible(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	first := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "at", AfterSeconds: 60, Instruction: "First timer"})
	wakeTick(t, f, s, first.ID)
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE issue_id=$1", issue)

	w := wakeCreate(t, f, s, issue, WakeupInput{
		AgentID: agent, Kind: "every", Mode: "continuous", IntervalSeconds: 60, ExpiresInSeconds: 3600, Instruction: "Check again",
	})
	wakeTick(t, f, s, w.ID)
	f.Exec(t, "UPDATE issue_wakeup SET expires_at=now()-interval '1 second' WHERE id=$1", w.ID)
	dropped := wakeTick(t, f, s, w.ID)
	if wakeRuns(t, f, w.ID) != 0 || dropped.Enabled || !dropped.TimedOutAt.Valid || dropped.LastError != wakeupSkippedTimerLimit {
		t.Fatalf("dropped timer: runs=%d enabled=%t timed_out=%t last_error=%q", wakeRuns(t, f, w.ID), dropped.Enabled, dropped.TimedOutAt.Valid, dropped.LastError.String)
	}
	if n := f.Count(t, "SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action=$2 AND details->>'woke'='false' AND details->>'reason'=$3",
		issue, wakeupActivityTimedOut, wakeupReasonTimerLimit); n != 1 {
		t.Fatalf("timeline entries for the dropped timer = %d, want 1", n)
	}
}

func TestWakeupDeadlineFallbackBypassesBlockedAndTimerOnlyLimits(t *testing.T) {
	f, s, issue, agent := conditionFixture(t)
	first := wakeCreate(t, f, s, issue, WakeupInput{
		AgentID: agent, Kind: "at", AfterSeconds: 60, Instruction: "Earlier timer",
	})
	wakeTick(t, f, s, first.ID)
	firstTask, err := f.q.FindPendingWakeupTask(context.Background(), util.UUIDToString(first.ID))
	if err != nil {
		t.Fatal(err)
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", firstTask.ID)

	fallback := wakeCreate(t, f, s, issue, WakeupInput{
		AgentID: agent, Kind: "event", EventTypes: []string{"comment.created"},
		Instruction: "Check at the deadline", ExpiresInSeconds: 60, OnTimeout: "wake",
	})
	wakeSetStatus(t, f, issue, "blocked")
	f.Exec(t, "UPDATE issue_wakeup SET expires_at=now()-interval '1 second' WHERE id=$1", fallback.ID)
	wakeDispatch(t, s, fallback)

	got, err := f.q.LocklessWakeup(context.Background(), fallback.ID)
	if err != nil {
		t.Fatal(err)
	}
	if wakeRuns(t, f, fallback.ID) != 1 || !got.TimedOutAt.Valid || got.Enabled {
		t.Fatalf("deadline fallback did not run while blocked: runs=%d timed_out=%t enabled=%t", wakeRuns(t, f, fallback.ID), got.TimedOutAt.Valid, got.Enabled)
	}
}

// jsonUnmarshalField keeps assertions about the persisted task context small.
func jsonUnmarshalField(raw []byte, key string, out any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	return json.Unmarshal(fields[key], out)
}
