package service

import (
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
)

// A condition wait (--until-*) with --expires-in and --on-timeout wake is the
// dead-man switch agents leave on an issue they set to blocked. Only timer
// inputs are held while an issue is blocked, so the deadline must still start
// exactly one run through the scheduler.
func TestConditionDeadlineWakesBlockedIssueThroughScheduler(t *testing.T) {
	for name, spec := range map[string]map[string]any{
		"until_status":    {"type": "issue_field", "field": "status", "value": "in_review"},
		"until_pr_merged": {"type": "pull_request", "event": "merged"},
	} {
		t.Run(name, func(t *testing.T) {
			f, s, issue, agent := conditionFixture(t)
			w := wakeCreate(t, f, s, issue, WakeupInput{
				AgentID: agent, Kind: "event", Instruction: "Escalate if nothing changed",
				Condition: condition(t, spec), ExpiresInSeconds: 3600, OnTimeout: "wake",
			})
			wakeSetStatus(t, f, issue, "blocked")
			drainTick(t, s, w.WorkspaceID)
			if n := wakeRuns(t, f, w.ID); n != 0 {
				t.Fatalf("unmet condition started %d runs before its deadline", n)
			}

			f.Exec(t, "UPDATE issue_wakeup SET expires_at=now()-interval '1 second' WHERE id=$1", w.ID)
			drainTick(t, s, w.WorkspaceID)
			drainTick(t, s, w.WorkspaceID)
			if n := wakeRuns(t, f, w.ID); n != 1 {
				t.Fatalf("deadline on a blocked issue started %d runs, want 1", n)
			}
			task, err := f.q.FindPendingWakeupTask(t.Context(), util.UUIDToString(w.ID))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(task.HandoffNote.String, wakeupTimeoutEventType) {
				t.Fatalf("run does not say the deadline passed: %s", task.HandoffNote.String)
			}
			got, err := f.q.LocklessWakeup(t.Context(), w.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Enabled || !got.TimedOutAt.Valid {
				t.Fatalf("rule did not end at its deadline: enabled=%t timed_out=%t", got.Enabled, got.TimedOutAt.Valid)
			}
		})
	}
}
