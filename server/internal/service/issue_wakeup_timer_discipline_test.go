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
	wakeSetStatus(t, f, issue, "in_progress")
	fired := wakeTick(t, f, s, w.ID)
	if fired.FireCount != 1 || wakeRuns(t, f, w.ID) != 1 {
		t.Fatalf("unblocked timer did not fire: fire_count=%d runs=%d", fired.FireCount, wakeRuns(t, f, w.ID))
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
