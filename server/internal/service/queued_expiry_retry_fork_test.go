package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

func TestQueuedExpiredRetryEligibility(t *testing.T) {
	const expired = string(taskfailure.ReasonQueuedExpired)
	issue := util.MustParseUUID("11111111-1111-1111-1111-111111111111")
	started := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	marker := func(reason string) pgtype.Text { return pgtype.Text{String: reason, Valid: true} }
	for _, tc := range []struct {
		name   string
		reason string
		task   db.AgentTaskQueue
		want   bool
	}{
		{"first expiry", expired, db.AgentTaskQueue{IssueID: issue, Attempt: 1, MaxAttempts: 2}, true},
		{"second expiry", expired, db.AgentTaskQueue{IssueID: issue, Attempt: 2, MaxAttempts: 2, AutoRetryReason: marker(expired)}, false},
		{"second expiry with attempts left", expired, db.AgentTaskQueue{IssueID: issue, Attempt: 2, MaxAttempts: 9, AutoRetryReason: marker(expired)}, false},
		{"retry fails for another retryable reason", "runtime_offline", db.AgentTaskQueue{IssueID: issue, Attempt: 2, MaxAttempts: 9, StartedAt: started, AutoRetryReason: marker(expired)}, false},
		{"retry fails on the network, which raises its own ceiling", string(taskfailure.ReasonAgentProviderNetwork), db.AgentTaskQueue{IssueID: issue, Attempt: 2, MaxAttempts: 2, StartedAt: started, AutoRetryReason: marker(expired)}, false},
		{"retry of another failure expires", expired, db.AgentTaskQueue{IssueID: issue, Attempt: 2, MaxAttempts: 9, AutoRetryReason: marker("timeout")}, false},
		{"a task that started did not expire in the queue", expired, db.AgentTaskQueue{IssueID: issue, Attempt: 1, MaxAttempts: 2, StartedAt: started}, false},
		{"single-attempt task", expired, db.AgentTaskQueue{IssueID: issue, Attempt: 1, MaxAttempts: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryEligible(tc.reason, tc.task); got != tc.want {
				t.Fatalf("retryEligible = %v, want %v", got, tc.want)
			}
		})
	}
}

// expiredTask queues a run on the issue and fails it the way the expiry sweep
// does.
func expiredTask(t *testing.T, f principalFixture, issue pgtype.UUID, agent string, over testutil.Cols) db.AgentTaskQueue {
	t.Helper()
	cols := testutil.Cols{
		"issue_id": issue, "runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
		"status": "failed", "failure_reason": "queued_expired", "completed_at": testutil.Raw("now()"),
	}
	for k, v := range over {
		cols[k] = v
	}
	return taskByID(t, f, parseTestUUID(t, f.Task(t, agent, cols)))
}

func taskByID(t *testing.T, f principalFixture, id pgtype.UUID) db.AgentTaskQueue {
	t.Helper()
	task, err := f.q.GetAgentTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestQueuedExpiryRetriesExactlyOnce(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	ctx := context.Background()
	source := f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "completed",
		"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")})
	parent := expiredTask(t, f, issue, agent, testutil.Cols{"rerun_of_task_id": source, "force_fresh_session": true})

	child, err := s.Tasks.MaybeRetryFailedTask(ctx, parent)
	if err != nil || child == nil {
		t.Fatalf("first expiry: child=%v err=%v", child, err)
	}
	if child.Status != "queued" || child.Attempt != 2 || child.ParentTaskID != parent.ID || child.RetryOfTaskID != parent.ID {
		t.Fatalf("lineage: %+v", child)
	}
	if child.AutoRetryReason.String != "queued_expired" {
		t.Fatalf("auto_retry_reason = %q", child.AutoRetryReason.String)
	}
	if util.UUIDToString(child.RerunOfTaskID) != source || !child.ForceFreshSession {
		t.Fatalf("the retry lost the manual rerun's choices: %+v", child)
	}

	// The same failure handled again, as after a restart.
	again, err := s.Tasks.MaybeRetryFailedTask(ctx, parent)
	if err != nil || again != nil {
		t.Fatalf("repeat: child=%v err=%v", again, err)
	}

	// Second expiry, with the attempt ceiling lifted: only the persisted marker
	// stops it. A fresh service stands for a restarted server.
	f.Exec(t, "UPDATE agent_task_queue SET status='failed',failure_reason='queued_expired',completed_at=now(),max_attempts=9 WHERE id=$1", child.ID)
	restarted := &TaskService{Queries: s.Tasks.Queries, TxStarter: s.Tasks.TxStarter, Bus: s.Tasks.Bus}
	if next, err := restarted.MaybeRetryFailedTask(ctx, taskByID(t, f, child.ID)); err != nil || next != nil {
		t.Fatalf("second expiry: child=%v err=%v", next, err)
	}
	// Even the first expiry, handled once more, has had its retry.
	if next, err := restarted.MaybeRetryFailedTask(ctx, parent); err != nil || next != nil {
		t.Fatalf("parent replay: child=%v err=%v", next, err)
	}
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND auto_retry_reason IS NOT NULL", issue); n != 1 {
		t.Fatalf("automatic retries = %d, want 1", n)
	}
}

func TestQueuedExpiryConcurrentHandlersRetryOnce(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	parent := expiredTask(t, f, issue, agent, nil)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Tasks.MaybeRetryFailedTask(context.Background(), parent); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE parent_task_id=$1", parent.ID); n != 1 {
		t.Fatalf("children = %d, want 1", n)
	}
}

// The expiry retry that did start and then failed through the daemon's report
// is the chain's last automatic attempt too.
func TestQueuedExpiryRetryThatFailsLaterIsNotRetried(t *testing.T) {
	for _, reason := range []string{"timeout", string(taskfailure.ReasonAgentProviderNetwork)} {
		t.Run(reason, func(t *testing.T) {
			f, s, issue, agent := wakeFixture(t)
			ctx := context.Background()
			child, err := s.Tasks.MaybeRetryFailedTask(ctx, expiredTask(t, f, issue, agent, nil))
			if err != nil || child == nil {
				t.Fatalf("child=%v err=%v", child, err)
			}
			f.Exec(t, "UPDATE agent_task_queue SET max_attempts=9,dispatched_at=now() WHERE id=$1", child.ID)
			wakeStart(t, f, util.UUIDToString(child.ID))
			if _, err := s.Tasks.FailTask(ctx, child.ID, "failed", "", "", "", reason, false, "", ""); err != nil {
				t.Fatal(err)
			}
			if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE parent_task_id=$1", child.ID); n != 0 {
				t.Fatalf("the expiry retry was itself retried %d times", n)
			}
		})
	}
}
