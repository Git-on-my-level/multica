package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

const usageLimitError = "You've hit your weekly limit · resets Mon"

type poolFixture struct {
	*testutil.Fixture
	q       *db.Queries
	svc     *TaskService
	agentID string
}

func newPoolFixture(t *testing.T) poolFixture {
	t.Helper()
	pool := newResolveOriginatorPool(t)
	suffix := time.Now().UnixNano()
	bootstrap := testutil.New(pool, "", "")
	userID := bootstrap.User(t, "pool-owner", fmt.Sprintf("pool-owner-%d@example.com", suffix))
	workspaceID := bootstrap.Workspace(t, "runtime pool", fmt.Sprintf("runtime-pool-%d", suffix))
	fx := testutil.New(pool, workspaceID, userID)
	fx.Member(t, workspaceID, userID, "owner")
	q := db.New(pool)
	agentID := fx.Agent(t, "pooled agent", "", testutil.Cols{
		"runtime_selector": `{"provider":"codex","requires":["worker"]}`,
	})
	fx.Cleanup(t, `DELETE FROM agent_task_queue WHERE agent_id = $1`, agentID)
	return poolFixture{Fixture: fx, q: q, svc: NewTaskService(q, pool, nil, events.New()), agentID: agentID}
}

func (f poolFixture) worker(t *testing.T, name, headroom string) string {
	t.Helper()
	return f.Runtime(t, name, testutil.Cols{
		"provider": "codex", "capabilities": `["worker"]`, "headroom": headroom,
	})
}

func (f poolFixture) run(t *testing.T, runtimeID string, over testutil.Cols) string {
	t.Helper()
	cols := testutil.Cols{
		"runtime_id": runtimeID, "status": "running", "attempt": 1, "max_attempts": 2,
		"session_id": "session-on-failed-runtime",
	}
	for k, v := range over {
		cols[k] = v
	}
	if _, ok := cols["issue_id"]; !ok {
		cols["issue_id"] = f.Issue(t, "pooled work", testutil.Cols{"assignee_type": "agent", "assignee_id": f.agentID})
	}
	return f.Task(t, f.agentID, cols)
}

func (f poolFixture) fail(t *testing.T, taskID, message, reason string) *db.AgentTaskQueue {
	t.Helper()
	if _, err := f.svc.FailTask(context.Background(), util.MustParseUUID(taskID), message, "", "", "", reason, false, "", ""); err != nil {
		t.Fatalf("FailTask: %v", err)
	}
	parent, err := f.q.GetAgentTask(context.Background(), util.MustParseUUID(taskID))
	if err != nil || parent.Status != "failed" {
		t.Fatalf("parent = %q, %v; want failed", parent.Status, err)
	}
	if f.Count(t, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, taskID) == 0 {
		return nil
	}
	var childID pgtype.UUID
	f.QueryRow(t, `SELECT id FROM agent_task_queue WHERE parent_task_id = $1`, taskID).Scan(&childID)
	child, err := f.q.GetAgentTask(context.Background(), childID)
	if err != nil {
		t.Fatal(err)
	}
	return &child
}

func (f poolFixture) claim(t *testing.T, runtimeID string, batch bool) *db.AgentTaskQueue {
	t.Helper()
	if !batch {
		task, err := f.svc.ClaimTaskForRuntime(context.Background(), util.MustParseUUID(runtimeID))
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		return task
	}
	tasks, _, err := f.svc.ClaimTasksForRuntimes(context.Background(), []pgtype.UUID{util.MustParseUUID(runtimeID)}, 1)
	if err != nil {
		t.Fatalf("batch claim: %v", err)
	}
	if len(tasks) == 0 {
		return nil
	}
	return &tasks[0]
}

func TestPoolFailoverMovesExhaustedTaskToAnotherRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		batch         bool
	}{
		{"usage limit", usageLimitError, false},
		{"usage limit, batch claim", usageLimitError, true},
		{"model at capacity", "Selected model is at capacity. Please try a different model.", false},
		{"rate limited", "HTTP 429 Too Many Requests", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPoolFixture(t)
			a := f.worker(t, "a", `{"admitting":true,"quota_account":"codex"}`)
			sameAccount := f.worker(t, "a2", `{"admitting":true,"quota_account":"codex"}`)
			b := f.worker(t, "b", `{"admitting":true,"quota_account":"codex-2"}`)

			child := f.fail(t, f.run(t, a, nil), tc.message, "")
			if child == nil {
				t.Fatal("no failover attempt was queued")
			}
			if child.Status != "queued" || child.RuntimeID.Valid || child.SessionID.Valid || child.Attempt != 2 || child.MaxAttempts != poolFailoverMaxAttempts {
				t.Fatalf("child = status %s runtime %v session %v attempt %d/%d", child.Status, child.RuntimeID.Valid, child.SessionID.Valid, child.Attempt, child.MaxAttempts)
			}
			for _, exhausted := range []string{a, sameAccount} {
				if got := f.claim(t, exhausted, tc.batch); got != nil {
					t.Fatalf("exhausted runtime claimed task %s", util.UUIDToString(got.ID))
				}
			}
			got := f.claim(t, b, tc.batch)
			if got == nil || got.ID != child.ID || got.RuntimeID != util.MustParseUUID(b) {
				t.Fatalf("runtime b claimed %+v, want the failover attempt", got)
			}
		})
	}
}

// A chain visits each runtime once and stops when the pool is exhausted.
func TestPoolFailoverStopsWhenPoolIsExhausted(t *testing.T) {
	f := newPoolFixture(t)
	a, b := f.worker(t, "a", `{}`), f.worker(t, "b", `{}`)

	first := f.fail(t, f.run(t, a, nil), usageLimitError, "")
	if first == nil {
		t.Fatal("no failover attempt after runtime a")
	}
	claimed := f.claim(t, b, false)
	if claimed == nil {
		t.Fatal("runtime b did not claim the failover attempt")
	}
	f.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, claimed.ID)
	if again := f.fail(t, util.UUIDToString(claimed.ID), usageLimitError, ""); again != nil {
		t.Fatalf("exhausted pool still queued attempt %d", again.Attempt)
	}
}

func TestPoolFailoverStopsAtAttemptCap(t *testing.T) {
	f := newPoolFixture(t)
	runtimes := []string{f.worker(t, "a", `{}`), f.worker(t, "b", `{}`), f.worker(t, "c", `{}`), f.worker(t, "d", `{}`)}
	taskID, attempts := f.run(t, runtimes[0], nil), 1
	for {
		child := f.fail(t, taskID, usageLimitError, "")
		if child == nil {
			break
		}
		attempts++
		var ctxValue struct {
			Exclusion poolFailoverExclusion `json:"pool_failover"`
		}
		if err := json.Unmarshal(child.Context, &ctxValue); err != nil || len(ctxValue.Exclusion.RuntimeIDs) != attempts-1 {
			t.Fatalf("attempt %d exclusion = %+v, %v", attempts, ctxValue.Exclusion, err)
		}
		next := runtimes[slices.IndexFunc(runtimes, func(id string) bool { return !slices.Contains(ctxValue.Exclusion.RuntimeIDs, id) })]
		if got := f.claim(t, next, false); got == nil {
			t.Fatalf("attempt %d was not claimable by an unused runtime", attempts)
		}
		taskID = util.UUIDToString(child.ID)
		f.Exec(t, `UPDATE agent_task_queue SET status = 'running' WHERE id = $1`, taskID)
	}
	if attempts != poolFailoverMaxAttempts {
		t.Fatalf("attempts = %d, want %d", attempts, poolFailoverMaxAttempts)
	}
}

func TestPoolFailoverLeavesFailureStanding(t *testing.T) {
	for _, tc := range []struct {
		name     string
		headroom string
		over     testutil.Cols
		pin      bool
		offline  bool
		stale    bool
		message  string
	}{
		{name: "pinned agent", headroom: `{}`, pin: true},
		{name: "other runtime is out of quota", headroom: `{"admitting":false,"quota_admitting":false}`},
		{name: "other runtime is offline", headroom: `{}`, offline: true},
		{name: "other runtime stopped heartbeating", headroom: `{}`, stale: true},
		{name: "retries disabled", headroom: `{}`, over: testutil.Cols{"max_attempts": 1}},
		{name: "auth failure", headroom: `{}`, message: "401 unauthorized: invalid API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPoolFixture(t)
			a, b := f.worker(t, "a", `{}`), f.worker(t, "b", tc.headroom)
			if tc.pin {
				f.Exec(t, `UPDATE agent SET runtime_id = $1, runtime_selector = NULL WHERE id = $2`, a, f.agentID)
			}
			if tc.offline {
				f.Exec(t, `UPDATE agent_runtime SET status = 'offline' WHERE id = $1`, b)
			}
			if tc.stale {
				f.Exec(t, `UPDATE agent_runtime SET last_seen_at = now() - interval '1 hour' WHERE id = $1`, b)
			}
			message := usageLimitError
			if tc.message != "" {
				message = tc.message
			}
			if child := f.fail(t, f.run(t, a, tc.over), message, ""); child != nil {
				t.Fatalf("unexpected retry: %+v", child)
			}
		})
	}
}

// Momentary CPU, RAM or slot pressure is waited out in the queue.
func TestPoolFailoverQueuesBehindBusyRuntime(t *testing.T) {
	f := newPoolFixture(t)
	a := f.worker(t, "a", `{}`)
	b := f.worker(t, "b", `{"admitting":false,"quota_admitting":true}`)
	if child := f.fail(t, f.run(t, a, nil), usageLimitError, ""); child == nil {
		t.Fatal("a busy runtime with quota left should keep the task queued")
	}
	if got := f.claim(t, b, false); got != nil {
		t.Fatal("busy runtime claimed past its headroom gate")
	}
	f.Exec(t, `UPDATE agent_runtime SET headroom = '{"admitting":true}' WHERE id = $1`, b)
	if got := f.claim(t, b, false); got == nil {
		t.Fatal("runtime did not claim once it had headroom")
	}
}

func TestPoolFailoverEligibleBoundaries(t *testing.T) {
	id := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
	quota := taskfailure.ReasonAgentProviderQuotaLimit.String()
	base := db.AgentTaskQueue{Attempt: 1, MaxAttempts: 2, IssueID: id}
	for _, tc := range []struct {
		name   string
		reason string
		change func(*db.AgentTaskQueue)
		want   bool
	}{
		{"usage limit", quota, func(*db.AgentTaskQueue) {}, true},
		{"capacity", taskfailure.ReasonAgentProviderCapacityOrRateLimit.String(), func(*db.AgentTaskQueue) {}, true},
		{"network", taskfailure.ReasonAgentProviderNetwork.String(), func(*db.AgentTaskQueue) {}, false},
		{"chat", quota, func(t *db.AgentTaskQueue) { t.IssueID, t.ChatSessionID = pgtype.UUID{}, id }, true},
		{"attempt cap", quota, func(t *db.AgentTaskQueue) { t.Attempt, t.MaxAttempts = 3, 10 }, false},
		{"autopilot", quota, func(t *db.AgentTaskQueue) { t.AutopilotRunID = id }, false},
		{"triage", quota, func(t *db.AgentTaskQueue) { t.Context = []byte(`{"type":"triage"}`) }, false},
		{"unlinked", quota, func(t *db.AgentTaskQueue) { t.IssueID = pgtype.UUID{} }, false},
		{"same-session retry", quota, func(t *db.AgentTaskQueue) { t.Context = []byte(`{"same_session_retry":{"session_id":"s"}}`) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := base
			tc.change(&task)
			if got := poolFailoverEligible(tc.reason, task); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}
