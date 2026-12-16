package service

import (
	"context"
	"fmt"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

const hermesStartupError = `hermes session/resume failed: session/resume: Internal error (code=-32603, data={"details":"Gateway starting: deadline"})`
const hermesNewSessionStartupError = `hermes session/new failed: session/new: Internal error (code=-32603, data={"details":"Gateway starting: deadline"})`

func TestHermesGatewayResumeStartupRetryEligibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*db.AgentTaskQueue)
		want   bool
	}{
		{"issue", func(t *db.AgentTaskQueue) {}, true},
		{"chat", func(t *db.AgentTaskQueue) { t.ChatSessionID = t.IssueID; t.IssueID = pgtype.UUID{} }, true},
		{"no session", func(t *db.AgentTaskQueue) { t.SessionID = pgtype.Text{} }, false},
		{"fresh forced", func(t *db.AgentTaskQueue) { t.ForceFreshSession = true }, false},
		{"retired", func(t *db.AgentTaskQueue) { t.RetiredSessionID = t.SessionID }, false},
		{"rollout missing", func(t *db.AgentTaskQueue) { t.SessionRolloutMissing = true }, false},
		{"budget exhausted", func(t *db.AgentTaskQueue) { t.Attempt = 2 }, false},
		{"retry disabled", func(t *db.AgentTaskQueue) { t.MaxAttempts = 1 }, false},
		{"one recovery despite larger budget", func(t *db.AgentTaskQueue) { t.Attempt = 2; t.MaxAttempts = 10 }, false},
		{"autopilot", func(t *db.AgentTaskQueue) { t.AutopilotRunID = t.IssueID }, false},
		{"triage", func(t *db.AgentTaskQueue) { t.Context = []byte(`{"type":"triage"}`) }, false},
		{"cancelled", func(t *db.AgentTaskQueue) { t.Status = "cancelled" }, false},
		{"no issue or chat", func(t *db.AgentTaskQueue) { t.IssueID = pgtype.UUID{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := db.AgentTaskQueue{Status: "running", Attempt: 1, MaxAttempts: 2, IssueID: pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, SessionID: pgtype.Text{String: "existing-session", Valid: true}}
			tc.mutate(&task)
			reason := taskfailure.Classify(hermesStartupError).String()
			if got := hermesGatewayStartupRetryEligible(reason, hermesStartupError, task); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
			if hermesGatewayStartupRetryEligible("agent_error.context_overflow", hermesStartupError, task) {
				t.Fatal("unsafe reason retried")
			}
			if hermesGatewayStartupRetryEligible(reason, "hermes session/resume failed: Internal error", task) {
				t.Fatal("unrelated error retried")
			}
			if hermesGatewayStartupRetryEligible(reason, "hermes session/resume failed: authentication failed", task) {
				t.Fatal("auth error retried")
			}
			if retryEligible(reason, task) {
				t.Fatal("historical sweeper must not retry this class")
			}
		})
	}
}

func TestHermesGatewayNewSessionRetryEligibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*db.AgentTaskQueue)
		want   bool
	}{
		{"issue", func(t *db.AgentTaskQueue) {}, true},
		{"chat", func(t *db.AgentTaskQueue) { t.ChatSessionID = t.IssueID; t.IssueID = pgtype.UUID{} }, true},
		{"autopilot", func(t *db.AgentTaskQueue) { t.AutopilotRunID = t.IssueID; t.IssueID = pgtype.UUID{} }, true},
		{"fresh forced", func(t *db.AgentTaskQueue) { t.ForceFreshSession = true }, false},
		{"retired", func(t *db.AgentTaskQueue) { t.RetiredSessionID = pgtype.Text{String: "ses_retired", Valid: true} }, false},
		{"rollout missing", func(t *db.AgentTaskQueue) { t.SessionRolloutMissing = true }, false},
		{"budget exhausted", func(t *db.AgentTaskQueue) { t.Attempt = 2 }, false},
		{"retry disabled", func(t *db.AgentTaskQueue) { t.MaxAttempts = 1 }, false},
		{"triage", func(t *db.AgentTaskQueue) { t.Context = []byte(`{"type":"triage"}`) }, false},
		{"cancelled", func(t *db.AgentTaskQueue) { t.Status = "cancelled" }, false},
		{"unowned", func(t *db.AgentTaskQueue) { t.IssueID = pgtype.UUID{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := db.AgentTaskQueue{Status: "running", Attempt: 1, MaxAttempts: 2, IssueID: pgtype.UUID{Bytes: [16]byte{1}, Valid: true}}
			tc.mutate(&task)
			reason := taskfailure.Classify(hermesNewSessionStartupError).String()
			if got := hermesGatewayStartupRetryEligible(reason, hermesNewSessionStartupError, task); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHermesGatewayRetryDelay(t *testing.T) {
	for i := 0; i < 100; i++ {
		if delay := hermesGatewayRetryDelay(); delay < 5*time.Second || delay >= 10*time.Second {
			t.Fatalf("delay = %v", delay)
		}
	}
}

func TestHermesGatewayStartupRetryTransaction(t *testing.T) {
	for _, name := range []string{"issue", "chat", "exhausted", "disabled", "second attempt", "no session", "unsafe", "triage", "autopilot", "cancelled", "unrelated", "authentication", "pending successor", "missing rollout", "retired session", "historical", "new issue", "new chat", "new autopilot", "new forced fresh", "new historical"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pool := newResolveOriginatorPool(t)
			q := db.New(pool)
			bootstrap := testutil.New(pool, "", "")
			suffix := time.Now().UnixNano()
			user := bootstrap.User(t, "Hermes retry owner", fmt.Sprintf("hermes-retry-%d@example.com", suffix))
			workspace := bootstrap.Workspace(t, "Hermes retry", fmt.Sprintf("hermes-retry-%d", suffix))
			fx := testutil.New(pool, workspace, user)
			fx.Member(t, workspace, user, "owner")
			runtime := fx.Runtime(t, "fixture runtime")
			agent := fx.Agent(t, "Hermes fixture", runtime)
			issue := fx.Issue(t, "resume startup deadline")
			cols := testutil.Cols{"runtime_id": runtime, "issue_id": issue, "status": "running", "attempt": 1, "max_attempts": 2, "work_dir": "/fixture/workdir"}
			raw, reason, sessionID := hermesStartupError, "", "ses_existing"
			missing, retired := false, ""
			switch name {
			case "new issue", "new chat", "new autopilot", "new forced fresh", "new historical":
				raw, sessionID = hermesNewSessionStartupError, ""
			}
			switch name {
			case "chat", "new chat":
				cols["issue_id"] = nil
				cols["chat_session_id"] = fx.ChatSession(t, agent)
			case "exhausted":
				cols["attempt"] = 2
			case "disabled":
				cols["max_attempts"] = 1
			case "second attempt":
				cols["attempt"] = 2
				cols["max_attempts"] = 10
			case "no session":
				sessionID = ""
			case "unsafe":
				cols["force_fresh_session"] = true
			case "triage":
				cols["context"] = []byte(`{"type":"triage"}`)
			case "autopilot", "new autopilot":
				autopilot := fx.Insert(t, "autopilot", testutil.Cols{
					"workspace_id": workspace, "title": "fixture autopilot", "assignee_type": "agent", "assignee_id": agent,
					"status": "active", "execution_mode": "run_only", "created_by_type": "member", "created_by_id": user,
				})
				cols["autopilot_run_id"] = fx.Insert(t, "autopilot_run", testutil.Cols{"autopilot_id": autopilot, "source": "manual", "status": "running"})
				if name == "new autopilot" {
					cols["issue_id"] = nil
				}
			case "new forced fresh":
				cols["force_fresh_session"] = true
			case "cancelled":
				cols["status"] = "cancelled"
			case "unrelated":
				raw = "hermes session/resume failed: Internal error (code=-32603)"
			case "authentication":
				raw = "hermes session/resume failed: authentication failed"
			case "missing rollout":
				missing = true
			case "retired session":
				retired = "ses_existing"
			case "historical", "new historical":
				cols["status"] = "failed"
				cols["failure_reason"] = "agent_error.provider_server_error"
				cols["error"] = raw
				cols["session_id"] = sessionID
			}
			parentID := fx.Task(t, agent, cols)
			fx.Cleanup(t, `DELETE FROM agent_task_queue WHERE parent_task_id = $1`, parentID)
			if name == "pending successor" {
				fx.Task(t, agent, testutil.Cols{"runtime_id": runtime, "issue_id": issue, "status": "queued"})
			}
			svc := &TaskService{Queries: q, TxStarter: pool, Bus: events.New()}
			before := time.Now()
			var parent *db.AgentTaskQueue
			var err error
			if name == "historical" || name == "new historical" {
				row, e := q.GetAgentTask(ctx, mustHermesTestUUID(parentID))
				if e != nil {
					t.Fatal(e)
				}
				parent, err = svc.MaybeRetryFailedTask(ctx, row)
				if parent != nil {
					t.Fatal("historical failure retried")
				}
			} else {
				parent, err = svc.FailTask(ctx, mustHermesTestUUID(parentID), raw, sessionID, "/fixture/workdir", "", reason, missing, retired, "")
			}
			if err != nil && name != "cancelled" {
				t.Fatal(err)
			}
			var n int
			fx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, parentID).Scan(&n)
			want := name == "issue" || name == "chat" || name == "new issue" || name == "new chat" || name == "new autopilot"
			if !want {
				if n != 0 {
					t.Fatalf("unexpected children: %d", n)
				}
				return
			}
			if n != 1 {
				t.Fatalf("children = %d, want 1", n)
			}
			var childID string
			fx.QueryRow(t, `SELECT id::text FROM agent_task_queue WHERE parent_task_id = $1`, parentID).Scan(&childID)
			child, e := q.GetAgentTask(ctx, mustHermesTestUUID(childID))
			if e != nil {
				t.Fatal(e)
			}
			if child.Status != "deferred" || child.SessionID.String != sessionID || child.WorkDir.String != "/fixture/workdir" || child.ForceFreshSession || child.Attempt != 2 || child.MaxAttempts != 2 || child.RuntimeID != parent.RuntimeID {
				t.Fatalf("bad retry: %+v", child)
			}
			if !child.FireAt.Valid || child.FireAt.Time.Before(before.Add(5*time.Second)) || child.FireAt.Time.After(time.Now().Add(10*time.Second)) {
				t.Fatalf("fire_at = %+v", child.FireAt)
			}
			if name == "new autopilot" {
				(&AutopilotService{Queries: q, Bus: events.New()}).SyncRunFromTask(ctx, *parent)
				var status string
				fx.QueryRow(t, `SELECT status FROM autopilot_run WHERE id = $1`, child.AutopilotRunID).Scan(&status)
				if status != "running" {
					t.Fatalf("autopilot settled before retry: %q", status)
				}
			}
			// Repeated completion callbacks and orphan sweeping cannot add a sibling.
			_, _ = svc.FailTask(ctx, mustHermesTestUUID(parentID), raw, sessionID, "/fixture/workdir", "", reason, false, "", "")
			if retry, e := svc.MaybeRetryFailedTask(ctx, *parent); e != nil || retry != nil {
				t.Fatalf("sweeper: retry=%v err=%v", retry, e)
			}
			fx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id = $1`, parentID).Scan(&n)
			if n != 1 {
				t.Fatalf("duplicate children: %d", n)
			}
			// Even a larger configured budget permits no second startup recovery.
			fx.Exec(t, `UPDATE agent_task_queue SET status='running', max_attempts=10 WHERE id=$1`, childID)
			second, e := svc.FailTask(ctx, child.ID, raw, sessionID, "/fixture/workdir", "", reason, false, "", "")
			if e != nil {
				t.Fatal(e)
			}
			fx.QueryRow(t, `SELECT count(*) FROM agent_task_queue WHERE parent_task_id=$1`, childID).Scan(&n)
			if n != 0 {
				t.Fatalf("second recovery created %d children", n)
			}
			if name == "new autopilot" {
				(&AutopilotService{Queries: q, Bus: events.New()}).SyncRunFromTask(ctx, *second)
				var status string
				fx.QueryRow(t, `SELECT status FROM autopilot_run WHERE id = $1`, child.AutopilotRunID).Scan(&status)
				if status != "failed" {
					t.Fatalf("autopilot did not settle after final attempt: %q", status)
				}
				// A delayed repair can replay the parent after its child settled.
				fx.Exec(t, `UPDATE autopilot_run SET status='running' WHERE id=$1`, child.AutopilotRunID)
				(&AutopilotService{Queries: q, Bus: events.New()}).SyncRunFromTask(ctx, *parent)
				fx.QueryRow(t, `SELECT status FROM autopilot_run WHERE id = $1`, child.AutopilotRunID).Scan(&status)
				if status != "failed" {
					t.Fatalf("terminal child held the parent open: %q", status)
				}
				grandchildID := fx.Task(t, agent, testutil.Cols{
					"runtime_id": runtime, "autopilot_run_id": child.AutopilotRunID,
					"parent_task_id": childID, "status": "deferred", "attempt": 3, "max_attempts": 10,
				})
				fx.Exec(t, `UPDATE autopilot_run SET status='running' WHERE id=$1`, child.AutopilotRunID)
				(&AutopilotService{Queries: q, Bus: events.New()}).SyncRunFromTask(ctx, *parent)
				fx.QueryRow(t, `SELECT status FROM autopilot_run WHERE id = $1`, child.AutopilotRunID).Scan(&status)
				if status != "running" {
					t.Fatalf("ancestor overrode an active retry descendant: %q", status)
				}
				fx.Exec(t, `UPDATE agent_task_queue SET status='completed' WHERE id=$1`, grandchildID)
				(&AutopilotService{Queries: q, Bus: events.New()}).SyncRunFromTask(ctx, *parent)
				fx.QueryRow(t, `SELECT status FROM autopilot_run WHERE id = $1`, child.AutopilotRunID).Scan(&status)
				if status != "completed" {
					t.Fatalf("ancestor overrode the retry leaf outcome: %q", status)
				}
			}
		})
	}
}

func mustHermesTestUUID(raw string) pgtype.UUID {
	id, err := util.ParseUUID(raw)
	if err != nil {
		panic(err)
	}
	return id
}
