package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestRetryEligibleDaemonShutdownBudget(t *testing.T) {
	for _, tc := range []struct {
		reason       string
		attempt, max int32
		want         bool
	}{
		{"runtime_recovery", 1, 2, true},
		{"runtime_recovery", 2, 2, false},
		{"runtime_recovery", 1, 1, false},
		{"cancelled", 1, 2, false},
	} {
		task := db.AgentTaskQueue{Attempt: tc.attempt, MaxAttempts: tc.max, IssueID: pgtype.UUID{Valid: true}, SessionID: pgtype.Text{String: "existing-session", Valid: true}, Error: pgtype.Text{String: "daemon shut down while task was in flight", Valid: true}}
		if got := retryEligible(tc.reason, task); got != tc.want {
			t.Errorf("retryEligible(%s, %d/%d) = %v, want %v", tc.reason, tc.attempt, tc.max, got, tc.want)
		}
		if ceiling := retryAttemptCeiling(tc.reason, tc.max); ceiling != tc.max {
			t.Errorf("%s widened budget to %d", tc.reason, ceiling)
		}
	}
	if resumeUnsafeFailureReason("runtime_recovery") {
		t.Fatal("shutdown must preserve the resumable session")
	}
}

func TestRetryEligibleDaemonShutdown(t *testing.T) {
	base := db.AgentTaskQueue{Attempt: 1, MaxAttempts: 2, IssueID: pgtype.UUID{Valid: true}, SessionID: pgtype.Text{String: "existing-session", Valid: true}, Error: pgtype.Text{String: "daemon shut down while task was in flight", Valid: true}}
	for _, tc := range []struct {
		name   string
		change func(*db.AgentTaskQueue)
		want   bool
	}{
		{"issue", func(*db.AgentTaskQueue) {}, true},
		{"chat", func(t *db.AgentTaskQueue) { t.IssueID.Valid = false; t.ChatSessionID.Valid = true }, true},
		{"missing session", func(t *db.AgentTaskQueue) { t.SessionID.Valid = false }, false},
		{"empty session", func(t *db.AgentTaskQueue) { t.SessionID.String = " " }, false},
		{"rollout missing", func(t *db.AgentTaskQueue) { t.SessionRolloutMissing = true }, false},
		{"fresh session", func(t *db.AgentTaskQueue) { t.ForceFreshSession = true }, false},
		{"ordinary manual rerun", func(t *db.AgentTaskQueue) { t.ForceFreshSession = true; t.RerunOfTaskID.Valid = true }, true},
		{"explicit fresh rerun", func(t *db.AgentTaskQueue) {
			t.ForceFreshSession = true
			t.RerunOfTaskID.Valid = true
			t.Context = []byte(`{"fresh_rerun":true}`)
		}, false},
		{"retired session", func(t *db.AgentTaskQueue) { t.RetiredSessionID = t.SessionID }, false},
		{"poisoned history", func(t *db.AgentTaskQueue) {
			t.Error = pgtype.Text{String: "daemon shut down while task was in flight; 400 invalid_request_error", Valid: true}
		}, false},
		{"exhausted budget", func(t *db.AgentTaskQueue) { t.Attempt = 2 }, false},
		{"disabled budget", func(t *db.AgentTaskQueue) { t.MaxAttempts = 1 }, false},
		{"one recovery even with larger budget", func(t *db.AgentTaskQueue) { t.Attempt = 2; t.MaxAttempts = 5 }, false},
		{"autopilot", func(t *db.AgentTaskQueue) { t.AutopilotRunID.Valid = true }, false},
		{"triage", func(t *db.AgentTaskQueue) { t.Context = []byte(`{"type":"triage"}`) }, false},
		{"unlinked", func(t *db.AgentTaskQueue) { t.IssueID.Valid = false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := base
			tc.change(&task)
			if got := retryEligible("runtime_recovery", task); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
	if delay := retryDelayForAttempt("runtime_recovery", 1); delay <= 0 {
		t.Fatal("daemon-wide recovery must be deferred")
	}
	for _, reason := range []string{"cancelled", "agent_error.unknown", "agent_error.provider_auth"} {
		if retryEligible(reason, base) {
			t.Fatalf("unexpected retry for %s", reason)
		}
	}
}

const sameSessionRetryCapabilities = `{"capabilities":["` + protocol.DaemonCapabilitySameSessionRetryV1 + `"]}`

func TestRetryEligibleDaemonShutdownTransitions(t *testing.T) {
	for _, callback := range []bool{true, false} {
		for _, tc := range []struct {
			name, metadata, session, provider string
			chat, custom, wantRetry           bool
		}{
			{name: "issue", metadata: sameSessionRetryCapabilities, session: "existing-session", wantRetry: true},
			{name: "chat", metadata: sameSessionRetryCapabilities, session: "existing-session", chat: true, wantRetry: true},
			{name: "Claude has no verified same-session transport", provider: "claude", metadata: sameSessionRetryCapabilities, session: "existing-session"},
			{name: "unknown provider has no verified same-session transport", provider: "unknown", metadata: sameSessionRetryCapabilities, session: "existing-session"},
			{name: "custom Codex has no verified same-session transport", provider: "codex", custom: true, metadata: sameSessionRetryCapabilities, session: "existing-session"},
			{name: "custom OpenCode retains verified same-session recovery", provider: "opencode", custom: true, metadata: sameSessionRetryCapabilities, session: "existing-session", wantRetry: true},
			{name: "legacy daemon", metadata: `{"capabilities":["` + protocol.DaemonCapabilityCursorRecoveryV1 + `"]}`, session: "existing-session"},
			{name: "no capability registration", metadata: `{}`, session: "existing-session"},
			{name: "invalid capability registration", metadata: `{"capabilities":"` + protocol.DaemonCapabilitySameSessionRetryV1 + `"}`, session: "existing-session"},
			{name: "missing session", metadata: sameSessionRetryCapabilities},
		} {
			// The startup path separately preserves legacy sessionless orphan recovery.
			if !callback && tc.session == "" {
				continue
			}
			t.Run(fmt.Sprintf("callback=%v/%s", callback, tc.name), func(t *testing.T) {
				ctx := context.Background()
				pool := sharedTestPool(t)
				bootstrap := testutil.New(pool, "", "")
				suffix := time.Now().UnixNano()
				user := bootstrap.User(t, "shutdown-owner", fmt.Sprintf("shutdown-%d@example.com", suffix))
				workspace := bootstrap.Workspace(t, "shutdown recovery", fmt.Sprintf("shutdown-%d", suffix))
				fx := testutil.New(pool, workspace, user)
				fx.Member(t, workspace, user, "owner")
				provider := tc.provider
				if provider == "" {
					provider = "codex"
				}
				runtime := fx.Runtime(t, "shutdown runtime", testutil.Cols{"metadata": tc.metadata, "provider": provider})
				if tc.custom {
					profile := fx.Insert(t, "runtime_profile", testutil.Cols{
						"workspace_id": workspace, "display_name": "custom recovery", "protocol_family": provider,
						"command_name": provider + "-custom", "created_by": user,
					})
					fx.Exec(t, `UPDATE agent_runtime SET profile_id = $1 WHERE id = $2`, profile, runtime)
					fx.Cleanup(t, `DELETE FROM runtime_profile WHERE id = $1`, profile)
				}
				agent := fx.Agent(t, "shutdown agent", runtime)
				cols := testutil.Cols{"runtime_id": runtime, "status": "running", "attempt": 1, "max_attempts": 2}
				if tc.chat {
					cols["chat_session_id"] = fx.ChatSession(t, agent)
				} else {
					cols["issue_id"] = fx.Issue(t, "interrupted work")
				}
				parent := fx.Task(t, agent, cols)
				fx.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id = $1`, parent)
				q := db.New(pool)
				svc := NewTaskService(q, pool, nil, events.New())
				parentUUID := util.MustParseUUID(parent)
				if callback {
					if _, err := svc.FailTask(ctx, parentUUID, "daemon shut down while task was in flight", tc.session, "/tmp/existing-work", "", "runtime_recovery", false, "", ""); err != nil {
						t.Fatal(err)
					}
				} else {
					fx.Exec(t, `UPDATE agent_task_queue SET session_id = NULLIF($2, ''), work_dir = '/tmp/existing-work' WHERE id = $1`, parentUUID, tc.session)
					lost, retried, err := svc.RecoverOrphanedTasksForRuntime(ctx, util.MustParseUUID(runtime), pgtype.Timestamptz{})
					if err != nil || len(lost) != 1 {
						t.Fatalf("recover orphan: %v, %v", lost, err)
					}
					if (retried == 1) != tc.wantRetry {
						t.Fatalf("recovery created %d retries, want retry = %v", retried, tc.wantRetry)
					}
				}
				failed, err := q.GetAgentTask(ctx, parentUUID)
				if err != nil {
					t.Fatal(err)
				}
				if failed.Status != "failed" || failed.FailureReason.String != "runtime_recovery" {
					t.Fatalf("original failure was lost: status=%q reason=%q", failed.Status, failed.FailureReason.String)
				}
				if !tc.wantRetry {
					var count int
					fx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, parent).Scan(&count)
					if count != 0 {
						t.Fatalf("recovery created %d children, want none", count)
					}
					return
				}
				var wg sync.WaitGroup
				for i := 0; i < 2; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						if child, err := svc.MaybeRetryFailedTask(ctx, failed); err != nil || child != nil {
							t.Errorf("repeated recovery = %v, %v", child, err)
						}
					}()
				}
				wg.Wait()
				var count int
				fx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, parent).Scan(&count)
				if count != 1 {
					t.Fatalf("children = %d, want 1", count)
				}
				var childID pgtype.UUID
				fx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE parent_task_id = $1`, parent).Scan(&childID)
				child, err := q.GetAgentTask(ctx, childID)
				if err != nil {
					t.Fatal(err)
				}
				wantStatus := "queued"
				if callback {
					wantStatus = "deferred"
				}
				if required, pinned := SameSessionRetry(child); !required || pinned != "existing-session" {
					t.Fatalf("recovery custody = %v, %q", required, pinned)
				}
				if child.Status != wantStatus || child.FireAt.Valid != callback || child.Attempt != 2 || child.MaxAttempts != 2 || child.SessionID.String != "existing-session" || child.WorkDir.String != "/tmp/existing-work" || child.ForceFreshSession || child.RuntimeID != failed.RuntimeID {
					t.Fatalf("invalid recovery child: %+v", child)
				}
				if callback {
					// A healthy runtime wins the expiry race. If it remains offline,
					// the deferred recovery must terminate after reconnect grace.
					fx.Exec(t, `UPDATE agent_task_queue SET fire_at = now() - interval '2 hours' WHERE id = $1`, childID)
					fx.Exec(t, `UPDATE agent_runtime SET status = 'online', last_seen_at = now() WHERE id = $1`, runtime)
					expiry := db.FailExpiredRuntimeReconnectRetriesParams{ReconnectGraceSecs: 60, MaxPerTick: 100}
					if _, err := svc.FailExpiredRuntimeReconnectRetries(ctx, expiry); err != nil {
						t.Fatal(err)
					}
					current, err := q.GetAgentTask(ctx, childID)
					if err != nil || current.Status != "deferred" {
						t.Fatalf("healthy runtime lost recovery: %v, %v", current.Status, err)
					}
					fx.Exec(t, `UPDATE agent_runtime SET status = 'offline', last_seen_at = now() - interval '2 hours' WHERE id = $1`, runtime)
					if _, err := svc.FailExpiredRuntimeReconnectRetries(ctx, expiry); err != nil {
						t.Fatal(err)
					}
					current, err = q.GetAgentTask(ctx, childID)
					if err != nil || current.Status != "failed" || current.FailureReason.String != "runtime_reconnect_timeout" {
						t.Fatalf("offline recovery did not expire: %v, %v, %v", current.Status, current.FailureReason, err)
					}
					if retry, err := svc.MaybeRetryFailedTask(ctx, current); err != nil || retry != nil {
						t.Fatalf("expired recovery retried: %v, %v", retry, err)
					}
				}
				// Explicitly cancelling the child consumes recovery, including for chat.
				fx.Exec(t, `UPDATE agent_task_queue SET status = 'cancelled' WHERE id = $1`, childID)
				if retry, err := svc.MaybeRetryFailedTask(ctx, failed); err != nil || retry != nil {
					t.Fatalf("cancelled recovery recreated: %v, %v", retry, err)
				}
			})
		}
	}
}

func TestRetryEligibleDaemonShutdownPreservesStartupRecovery(t *testing.T) {
	for _, status := range []string{"dispatched", "waiting_local_directory", "running"} {
		task := db.AgentTaskQueue{Status: status, Attempt: 1, MaxAttempts: 2, IssueID: pgtype.UUID{Valid: true}, Error: pgtype.Text{String: "daemon restarted before task launch", Valid: true}}
		if !retryEligible("runtime_recovery", task) || taskRetryDelay("runtime_recovery", task) != 0 {
			t.Fatalf("unlaunched startup recovery changed for %s", status)
		}
		task.Error.String = "daemon restarted while task was in flight"
		if !retryEligible("runtime_recovery", task) || taskRetryDelay("runtime_recovery", task) != 0 {
			t.Fatalf("legacy sessionless startup recovery changed for %s", status)
		}
	}
	waiting := db.AgentTaskQueue{
		Status: "waiting_local_directory", Attempt: 1, MaxAttempts: 2, IssueID: pgtype.UUID{Valid: true},
		Error: pgtype.Text{String: "daemon shut down while task was waiting for its local directory lock", Valid: true},
	}
	if !retryEligible("runtime_recovery", waiting) || taskRetryDelay("runtime_recovery", waiting) != 0 {
		t.Fatal("shutdown before obtaining the local directory lock must preserve unlaunched recovery")
	}
}

func TestRetryEligibleDaemonShutdownPreservesUnlaunchedChild(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	user := bootstrap.User(t, "shutdown-owner", fmt.Sprintf("unlaunched-%d@example.com", suffix))
	workspace := bootstrap.Workspace(t, "unlaunched retry", fmt.Sprintf("unlaunched-%d", suffix))
	fx := testutil.New(pool, workspace, user)
	fx.Member(t, workspace, user, "owner")
	runtime := fx.Runtime(t, "shutdown runtime")
	agent := fx.Agent(t, "shutdown agent", runtime)
	issue := fx.Issue(t, "unlaunched retry")
	dispatched := fx.Task(t, agent, testutil.Cols{
		"runtime_id": runtime, "issue_id": issue, "status": "dispatched",
		"attempt": 2, "max_attempts": 3, "session_id": "inherited-session",
	})
	fx.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id=$1`, dispatched)

	svc := NewTaskService(db.New(pool), pool, nil, events.New())
	lost, retried, err := svc.RecoverOrphanedTasksForRuntime(ctx, util.MustParseUUID(runtime), pgtype.Timestamptz{})
	if err != nil || len(lost) != 1 || lost[0].Error.String != "daemon restarted before task launch" {
		t.Fatalf("unlaunched task misclassified: %v, %v", lost, err)
	}
	var attempt int
	var status string
	fx.QueryRow(t, `SELECT attempt, status FROM agent_task_queue WHERE retry_of_task_id=$1`, dispatched).Scan(&attempt, &status)
	if retried != 1 || attempt != 3 || status != "queued" {
		t.Fatalf("unlaunched recovery = %d retries, child attempt=%d status=%q", retried, attempt, status)
	}
}

func TestSameSessionRecoveryDiscoveryRequeuePreservesAttempt(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	bootstrap := testutil.New(pool, "", "")
	suffix := time.Now().UnixNano()
	user := bootstrap.User(t, "recovery-discovery", fmt.Sprintf("recovery-discovery-%d@example.com", suffix))
	workspace := bootstrap.Workspace(t, "recovery discovery", fmt.Sprintf("recovery-discovery-%d", suffix))
	fx := testutil.New(pool, workspace, user)
	fx.Member(t, workspace, user, "owner")
	runtime := fx.Runtime(t, "recovery runtime", testutil.Cols{"metadata": sameSessionRetryCapabilities, "provider": "codex"})
	agent := fx.Agent(t, "recovery agent", runtime)
	issue := fx.Issue(t, "interrupted recovery")
	parent := fx.Task(t, agent, testutil.Cols{
		"runtime_id": runtime, "issue_id": issue, "status": "running", "attempt": 1, "max_attempts": 2,
	})
	fx.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id = $1`, parent)
	q := db.New(pool)
	svc := NewTaskService(q, pool, nil, events.New())
	if _, err := svc.FailTask(ctx, util.MustParseUUID(parent), daemonShutdownDuringTurn, "original-session", "/tmp/original-work", "", "runtime_recovery", false, "", ""); err != nil {
		t.Fatal(err)
	}
	var childID pgtype.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM agent_task_queue WHERE parent_task_id = $1`, parent).Scan(&childID); err != nil {
		t.Fatal(err)
	}
	fx.Exec(t, `UPDATE agent_task_queue SET fire_at = now() - interval '1 second' WHERE id = $1`, childID)
	if err := svc.PromoteDueDeferredTasksForRuntime(ctx, util.MustParseUUID(runtime)); err != nil {
		t.Fatal(err)
	}
	params := db.ClaimAgentTaskParams{AgentID: util.MustParseUUID(agent), RuntimeID: util.MustParseUUID(runtime), PrepareLeaseSecs: 60}
	claimed, err := q.ClaimAgentTask(ctx, params)
	if err != nil || claimed.ID != childID {
		t.Fatalf("claim recovery = %+v, %v", claimed, err)
	}

	requeued, err := svc.RequeueSameSessionRecoveryForDiscovery(ctx, claimed)
	if err != nil {
		t.Fatalf("requeue lost original session: %v", err)
	}
	if requeued.ID != childID || requeued.Status != "deferred" || !requeued.FireAt.Valid || requeued.Attempt != 2 || requeued.MaxAttempts != 2 ||
		requeued.IssueID != claimed.IssueID || requeued.RetryOfTaskID != claimed.RetryOfTaskID ||
		requeued.SessionID.String != "original-session" || requeued.WorkDir.String != "/tmp/original-work" ||
		!SameSessionRecoveryRediscovery(*requeued) {
		t.Fatalf("rediscovery changed recovery identity or budget: %+v", requeued)
	}
	if required, session := SameSessionRetry(*requeued); !required || session != "original-session" {
		t.Fatalf("rediscovery lost session custody: required=%v session=%q", required, session)
	}
	original, err := q.GetAgentTask(ctx, util.MustParseUUID(parent))
	if err != nil || original.Status != "failed" || original.FailureReason.String != "runtime_recovery" {
		t.Fatalf("original failure was not preserved: %+v, %v", original, err)
	}

	// The same row can be reclaimed with its original budget after the bounded
	// discovery grace. A second loss cannot requeue it again, which bounds
	// discovery without a terminal row on the first transient miss.
	fx.Exec(t, `UPDATE agent_task_queue SET fire_at = now() - interval '1 second' WHERE id = $1`, childID)
	if err := svc.PromoteDueDeferredTasksForRuntime(ctx, util.MustParseUUID(runtime)); err != nil {
		t.Fatal(err)
	}
	secondClaim, err := q.ClaimAgentTask(ctx, params)
	if err != nil || secondClaim.ID != childID || secondClaim.Attempt != 2 {
		t.Fatalf("reclaim after rediscovery = %+v, %v", secondClaim, err)
	}
	if _, err := svc.RequeueSameSessionRecoveryForDiscovery(ctx, secondClaim); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second rediscovery error = %v, want pgx.ErrNoRows", err)
	}
	var children int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, parent).Scan(&children); err != nil || children != 1 {
		t.Fatalf("recovery children = %d, %v; want one unchanged task", children, err)
	}
}

func TestRetryEligibleDaemonShutdownChatOrdering(t *testing.T) {
	for _, release := range []string{"promote", "cancel", "expire", "startup"} {
		t.Run(release, func(t *testing.T) {
			ctx := context.Background()
			pool := sharedTestPool(t)
			bootstrap := testutil.New(pool, "", "")
			suffix := time.Now().UnixNano()
			user := bootstrap.User(t, "chat-recovery", fmt.Sprintf("chat-recovery-%d@example.com", suffix))
			workspace := bootstrap.Workspace(t, "chat recovery", fmt.Sprintf("chat-recovery-%d", suffix))
			fx := testutil.New(pool, workspace, user)
			fx.Member(t, workspace, user, "owner")
			runtime := fx.Runtime(t, "chat runtime", testutil.Cols{"status": "online", "last_seen_at": time.Now(), "metadata": sameSessionRetryCapabilities, "provider": "codex"})
			agent := fx.Agent(t, "chat recovery", runtime)
			chat := fx.ChatSession(t, agent)
			parent := fx.Task(t, agent, testutil.Cols{"runtime_id": runtime, "chat_session_id": chat, "status": "running", "attempt": 1, "max_attempts": 2})
			fx.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id=$1`, parent)
			// The queued follow-up exists before the callback inserts its recovery child.
			followup := fx.Task(t, agent, testutil.Cols{"runtime_id": runtime, "chat_session_id": chat, "status": "queued", "priority": 4})
			q := db.New(pool)
			svc := NewTaskService(q, pool, nil, events.New())
			failureMessage, session := "daemon shut down while task was in flight", "existing-session"
			if release == "startup" {
				failureMessage, session = "daemon restarted before task launch", ""
			}
			if _, err := svc.FailTask(ctx, util.MustParseUUID(parent), failureMessage, session, "/tmp/existing-work", "", "runtime_recovery", false, "", ""); err != nil {
				t.Fatal(err)
			}
			var recovery pgtype.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM agent_task_queue WHERE parent_task_id=$1`, parent).Scan(&recovery); err != nil {
				t.Fatal(err)
			}
			params := db.ClaimAgentTaskParams{AgentID: util.MustParseUUID(agent), RuntimeID: util.MustParseUUID(runtime), PrepareLeaseSecs: 60}
			if release == "startup" {
				got, err := q.ClaimAgentTask(ctx, params)
				if err != nil || got.ID != util.MustParseUUID(followup) {
					t.Fatalf("startup retry changed existing chat priority: %v, %v", got.ID, err)
				}
				return
			}
			fx.Exec(t, `UPDATE agent_task_queue SET fire_at=now()+interval '1 hour' WHERE id=$1`, recovery)
			if got, err := q.ClaimAgentTask(ctx, params); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("follow-up overtook deferred recovery: %v, %v", got.ID, err)
			}
			otherChat := fx.ChatSession(t, agent)
			other := fx.Task(t, agent, testutil.Cols{"runtime_id": runtime, "chat_session_id": otherChat, "status": "queued"})
			got, err := q.ClaimAgentTask(ctx, params)
			if err != nil || got.ID != util.MustParseUUID(other) {
				t.Fatalf("unrelated chat blocked: %v, %v", got.ID, err)
			}
			fx.Exec(t, `UPDATE agent_task_queue SET status='completed' WHERE id=$1`, other)
			switch release {
			case "promote":
				fx.Exec(t, `UPDATE agent_task_queue SET fire_at=now()-interval '1 second' WHERE id=$1`, recovery)
				if err := svc.PromoteDueDeferredTasksForRuntime(ctx, params.RuntimeID); err != nil {
					t.Fatal(err)
				}
				got, err = q.ClaimAgentTask(ctx, params)
				if err != nil || got.ID != recovery || got.SessionID.String != "existing-session" {
					t.Fatalf("recovery did not claim first: %v, %v", got.ID, err)
				}
				fx.Exec(t, `UPDATE agent_task_queue SET status='completed' WHERE id=$1`, recovery)
			case "cancel":
				fx.Exec(t, `UPDATE agent_task_queue SET status='cancelled' WHERE id=$1`, recovery)
			case "expire":
				fx.Exec(t, `UPDATE agent_task_queue SET fire_at=now()-interval '2 hours' WHERE id=$1`, recovery)
				fx.Exec(t, `UPDATE agent_runtime SET status='offline',last_seen_at=now()-interval '2 hours' WHERE id=$1`, runtime)
				if _, err := svc.FailExpiredRuntimeReconnectRetries(ctx, db.FailExpiredRuntimeReconnectRetriesParams{ReconnectGraceSecs: 60, MaxPerTick: 100}); err != nil {
					t.Fatal(err)
				}
				fx.Exec(t, `UPDATE agent_runtime SET status='online',last_seen_at=now() WHERE id=$1`, runtime)
			}
			got, err = q.ClaimAgentTask(ctx, params)
			if err != nil || got.ID != util.MustParseUUID(followup) {
				t.Fatalf("follow-up remained blocked: %v, %v", got.ID, err)
			}
		})
	}
}

func TestShutdownRetryUsesExistingBudgetAndSessionPolicy(t *testing.T) {
	for _, tc := range []struct {
		reason       string
		attempt, max int32
		want         bool
	}{
		{"runtime_recovery", 1, 2, true},
		{"runtime_recovery", 2, 2, false},
		{"runtime_recovery", 1, 1, false},
		{"cancelled", 1, 2, false},
	} {
		task := db.AgentTaskQueue{Attempt: tc.attempt, MaxAttempts: tc.max, IssueID: pgtype.UUID{Valid: true}}
		if got := retryEligible(tc.reason, task); got != tc.want {
			t.Errorf("retryEligible(%s, %d/%d) = %v, want %v", tc.reason, tc.attempt, tc.max, got, tc.want)
		}
		if ceiling := retryAttemptCeiling(tc.reason, tc.max); ceiling != tc.max {
			t.Errorf("%s widened budget to %d", tc.reason, ceiling)
		}
	}
	if resumeUnsafeFailureReason("runtime_recovery") {
		t.Fatal("shutdown must preserve the resumable session")
	}
}

// blockedIssueRun is a run on a staged sub-issue whose earlier stage is still
// open, so the issue has an unfinished blocker.
type blockedIssueRun struct {
	principalFixture
	issue   db.Issue
	agent   pgtype.UUID
	comment pgtype.UUID
}

func newBlockedIssueRun(t *testing.T) blockedIssueRun {
	t.Helper()
	ctx := t.Context()
	f, owner := newPrincipalFixture(t)
	agentID := f.privateAgentOwnedBy(t, owner, "blocked-retry")
	if err := f.q.SeedIssueStatusEntries(ctx, parseTestUUID(t, f.WorkspaceID)); err != nil {
		t.Fatal(err)
	}
	parentIssue := f.Issue(t, "Build")
	f.Issue(t, "Prerequisite", testutil.Cols{"parent_issue_id": parentIssue, "stage": 1, "status": "in_progress"})
	issueID := f.Issue(t, "Interrupted build", testutil.Cols{
		"parent_issue_id": parentIssue, "stage": 2, "status": "in_progress",
		"assignee_type": "agent", "assignee_id": agentID,
	})
	comment := f.Comment(t, issueID, "[@Builder](mention://agent/"+agentID+") Start this build now.")
	issue, err := f.q.GetIssue(ctx, parseTestUUID(t, issueID))
	if err != nil {
		t.Fatal(err)
	}
	admission, err := f.q.GetIssueRunAdmission(ctx, issue.ID)
	if err != nil || !admission.Blocked || admission.TriageState.Valid {
		t.Fatalf("want an open stage dependency and no triage, got %+v, err=%v", admission, err)
	}
	f.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue.ID)
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue.ID)
	return blockedIssueRun{principalFixture: f, issue: issue, agent: parseTestUUID(t, agentID), comment: parseTestUUID(t, comment)}
}

func (f blockedIssueRun) start(t *testing.T, task pgtype.UUID) {
	t.Helper()
	f.Exec(t, "UPDATE agent_task_queue SET status='running', started_at=now() WHERE id=$1", task)
}

func (f blockedIssueRun) runs(t *testing.T) []db.AgentTaskQueue {
	t.Helper()
	runs, err := f.q.ListTasksByIssue(t.Context(), f.issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// retryPaths are the two ways an interrupted run reaches its automatic retry.
var retryPaths = map[string]func(t *testing.T, f blockedIssueRun, task pgtype.UUID){
	"daemon reports the failure": func(t *testing.T, f blockedIssueRun, task pgtype.UUID) {
		t.Helper()
		if _, err := f.svc.TaskSvc.FailTask(t.Context(), task, "daemon restarted before task launch", "", "", "", "runtime_recovery", false, "", ""); err != nil {
			t.Fatalf("report shutdown: %v", err)
		}
	},
	"sweeper times the run out": func(t *testing.T, f blockedIssueRun, task pgtype.UUID) {
		t.Helper()
		f.Exec(t, "UPDATE agent_task_queue SET status='failed', failure_reason='timeout', completed_at=now() WHERE id=$1", task)
		parent, err := f.q.GetAgentTask(t.Context(), task)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.TaskSvc.MaybeRetryFailedTask(t.Context(), parent); err != nil {
			t.Fatalf("sweeper retry: %v", err)
		}
	},
}

// Blockers hold assignment-driven starts, not comments, so a comment run that
// was admitted past them is retried past them, whatever interrupted it.
func TestCommentRunRetriesWhileBlocked(t *testing.T) {
	origins := map[string]RunOrigin{"mention": OriginNamed, "assignee comment": OriginCommentAssignee}
	for pathName, interrupt := range retryPaths {
		for originName, origin := range origins {
			t.Run(pathName+"/"+originName, func(t *testing.T) {
				f := newBlockedIssueRun(t)
				parent, err := f.svc.TaskSvc.EnqueueTaskForMention(t.Context(), f.issue, f.agent, f.comment, origin)
				if err != nil {
					t.Fatalf("enqueue comment run: %v", err)
				}
				f.start(t, parent.ID)
				interrupt(t, f, parent.ID)

				runs := f.runs(t)
				if len(runs) != 2 {
					t.Fatalf("issue has %d runs after the interruption, want the failed run and its retry", len(runs))
				}
				retry, failed := runs[0], runs[1]
				if failed.ID != parent.ID || failed.Status != "failed" {
					t.Fatalf("original run = %v %s, want %v failed", failed.ID, failed.Status, parent.ID)
				}
				if retry.Status != "queued" || retry.Attempt != 2 || retry.MaxAttempts != 2 ||
					retry.RetryOfTaskID != parent.ID || retry.AgentID != f.agent || retry.TriggerCommentID != f.comment {
					t.Fatalf("unexpected retry: status=%s attempt=%d/%d retry_of=%v agent=%v trigger=%v",
						retry.Status, retry.Attempt, retry.MaxAttempts, retry.RetryOfTaskID, retry.AgentID, retry.TriggerCommentID)
				}

				// A second interruption uses up the original attempt budget.
				f.start(t, retry.ID)
				interrupt(t, f, retry.ID)
				if n := len(f.runs(t)); n != 2 {
					t.Fatalf("issue has %d runs after a second interruption, want 2", n)
				}
			})
		}
	}
}

// Reporting the same shutdown twice must not queue a second retry.
func TestRepeatedShutdownReportQueuesOneRetryWhileBlocked(t *testing.T) {
	f := newBlockedIssueRun(t)
	parent, err := f.svc.TaskSvc.EnqueueTaskForMention(t.Context(), f.issue, f.agent, f.comment, OriginNamed)
	if err != nil {
		t.Fatalf("enqueue named mention: %v", err)
	}
	f.start(t, parent.ID)
	report := retryPaths["daemon reports the failure"]
	report(t, f, parent.ID)
	report(t, f, parent.ID)
	if n := len(f.runs(t)); n != 2 {
		t.Fatalf("issue has %d runs after a repeated report, want 2", n)
	}
}

// The other side of the door: an assignment run still waits for the blockers,
// and Triage still refuses every automatic retry, comment runs included.
func TestInterruptedRunIsNotRetried(t *testing.T) {
	for pathName, interrupt := range retryPaths {
		t.Run(pathName+"/assignment run while blocked", func(t *testing.T) {
			f := newBlockedIssueRun(t)
			// No trigger comment, so this row is what an assignment admitted
			// before the blocker appeared leaves behind.
			run, err := f.svc.TaskSvc.EnqueueTaskForMention(t.Context(), f.issue, f.agent, pgtype.UUID{}, OriginNamed)
			if err != nil {
				t.Fatalf("enqueue run without a comment: %v", err)
			}
			f.start(t, run.ID)
			interrupt(t, f, run.ID)
			if runs := f.runs(t); len(runs) != 1 || runs[0].Status != "failed" {
				t.Fatalf("issue has %d runs, want only the failed one", len(runs))
			}
		})
		t.Run(pathName+"/comment run in triage", func(t *testing.T) {
			f := newBlockedIssueRun(t)
			parent, err := f.svc.TaskSvc.EnqueueTaskForMention(t.Context(), f.issue, f.agent, f.comment, OriginNamed)
			if err != nil {
				t.Fatalf("enqueue named mention: %v", err)
			}
			f.start(t, parent.ID)
			f.Exec(t, "UPDATE issue SET triage_state='pending' WHERE id=$1", f.issue.ID)
			interrupt(t, f, parent.ID)
			if runs := f.runs(t); len(runs) != 1 || runs[0].Status != "failed" {
				t.Fatalf("issue has %d runs, want only the failed one", len(runs))
			}
		})
	}
}
