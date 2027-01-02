package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// insertRunningIssueTask inserts an in-flight (running) task for the given agent
// on the given issue and returns its id, registering cleanup.
func insertRunningIssueTask(t *testing.T, agentID, issueID string) string {
	t.Helper()
	var taskID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO agent_task_queue (agent_id, runtime_id, status, priority, issue_id, started_at)
		VALUES ($1, (SELECT runtime_id FROM agent WHERE id = $1), 'running', 0, $2, now())
		RETURNING id
	`, agentID, issueID).Scan(&taskID); err != nil {
		t.Fatalf("insert running task: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), testutil.DeleteTaskByID, taskID) })
	return taskID
}

// insertAgentAssignedIssue inserts an issue assigned to the given agent and
// returns its id, registering cleanup.
func insertAgentAssignedIssue(t *testing.T, agentID string, number int, title string) string {
	t.Helper()
	var issueID string
	if err := testPool.QueryRow(context.Background(), `
		INSERT INTO issue (workspace_id, title, status, priority, creator_id, creator_type, number, position, assignee_type, assignee_id)
		VALUES ($1, $2, 'todo', 'medium', $3, 'member', $4, 0, 'agent', $5)
		RETURNING id
	`, testWorkspaceID, title, testUserID, number, agentID).Scan(&issueID); err != nil {
		t.Fatalf("insert issue: %v", err)
	}
	t.Cleanup(func() { testPool.Exec(context.Background(), testutil.DeleteIssueByID, issueID) })
	return issueID
}

// TestUpdateIssueReassignDoesNotCancelActiveTasks locks in the #4963 / MUL-4113
// decision: changing an issue's assignee cancels nothing. Both the previous
// assignee's own in-flight run and an unrelated (mention-triggered) run for a
// different agent must survive the reassignment.
func TestUpdateIssueReassignDoesNotCancelActiveTasks(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	ownerAgent := createHandlerTestAgent(t, "ReassignNoCancelOwner", []byte("[]"))
	mentionAgent := createHandlerTestAgent(t, "ReassignNoCancelMention", []byte("[]"))

	issueID := insertAgentAssignedIssue(t, ownerAgent, 92110, "reassign-no-cancel")
	ownerTask := insertRunningIssueTask(t, ownerAgent, issueID)
	mentionTask := insertRunningIssueTask(t, mentionAgent, issueID)

	// Reassign from ownerAgent to a member — a genuine assignee change that
	// does not itself enqueue a new agent run.
	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID, map[string]any{
		"assignee_type": "member",
		"assignee_id":   testUserID,
	})
	req = withURLParam(req, "id", issueID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue reassign: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if got := taskStatus(t, ownerTask); got != "running" {
		t.Fatalf("previous assignee's own task must survive reassignment, got status %q", got)
	}
	if got := taskStatus(t, mentionTask); got != "running" {
		t.Fatalf("unrelated agent's task must survive reassignment (no collateral cancel), got status %q", got)
	}
}

// TestBatchUpdateIssueReassignDoesNotCancelActiveTasks is the batch-path mirror
// of TestUpdateIssueReassignDoesNotCancelActiveTasks — BatchUpdateIssues shares
// the same no-cancel-on-reassign behavior.
func TestBatchUpdateIssueReassignDoesNotCancelActiveTasks(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	ownerAgent := createHandlerTestAgent(t, "BatchReassignNoCancelOwner", []byte("[]"))
	mentionAgent := createHandlerTestAgent(t, "BatchReassignNoCancelMention", []byte("[]"))

	issueID := insertAgentAssignedIssue(t, ownerAgent, 92111, "batch-reassign-no-cancel")
	ownerTask := insertRunningIssueTask(t, ownerAgent, issueID)
	mentionTask := insertRunningIssueTask(t, mentionAgent, issueID)

	w := httptest.NewRecorder()
	req := newRequest("POST", "/api/issues/batch-update", map[string]any{
		"issue_ids": []string{issueID},
		"updates": map[string]any{
			"assignee_type": "member",
			"assignee_id":   testUserID,
		},
	})
	testHandler.BatchUpdateIssues(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("BatchUpdateIssues reassign: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if got := taskStatus(t, ownerTask); got != "running" {
		t.Fatalf("previous assignee's own task must survive batch reassignment, got status %q", got)
	}
	if got := taskStatus(t, mentionTask); got != "running" {
		t.Fatalf("unrelated agent's task must survive batch reassignment, got status %q", got)
	}
}

// queuedTaskCountFor returns how many queued tasks the agent holds on the issue.
func queuedTaskCountFor(t *testing.T, issueID, agentID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_task_queue
		WHERE issue_id = $1 AND agent_id = $2 AND status = 'queued'
	`, issueID, agentID).Scan(&n); err != nil {
		t.Fatalf("count queued tasks: %v", err)
	}
	return n
}

// TestUpdateIssueReassignToAgentKeepsOldTaskAndEnqueuesNew covers the core
// handoff path the member-target tests above do not: reassigning from one agent
// to ANOTHER agent. The previous assignee's in-flight run must survive (the
// #4963 / MUL-4113 no-cancel guarantee), and the new assignee must still get
// its run enqueued by WillEnqueueRun — the two effects are independent.
func TestUpdateIssueReassignToAgentKeepsOldTaskAndEnqueuesNew(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}

	ownerAgent := createHandlerTestAgent(t, "ReassignAgentToAgentOwner", []byte("[]"))
	newAgent := createHandlerTestAgent(t, "ReassignAgentToAgentNew", []byte("[]"))

	issueID := insertAgentAssignedIssue(t, ownerAgent, 92112, "reassign-agent-to-agent")
	ownerTask := insertRunningIssueTask(t, ownerAgent, issueID)

	// Reassign from ownerAgent to newAgent — an agent→agent ownership handoff.
	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID, map[string]any{
		"assignee_type": "agent",
		"assignee_id":   newAgent,
	})
	req = withURLParam(req, "id", issueID)
	testHandler.UpdateIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("UpdateIssue reassign: expected 200, got %d: %s", w.Code, w.Body.String())
	}

	if got := taskStatus(t, ownerTask); got != "running" {
		t.Fatalf("previous agent's own task must survive agent→agent reassignment, got status %q", got)
	}
	if got := queuedTaskCountFor(t, issueID, newAgent); got != 1 {
		t.Fatalf("new assignee must get exactly one run enqueued, got %d queued tasks", got)
	}
}

// Assigning an issue skips the new assignee's own event wakeups only when the
// assignment starts a run that delivers the change. When it starts none, the
// wakeup keeps the change.
func TestAssignWhileBlockedCapturesAssigneeWakeup(t *testing.T) {
	agent := createHandlerTestAgent(t, "AssignWhileBlocked", []byte("[]"))
	cases := []struct {
		name         string
		status       string
		blocked      bool // before the assignment
		triage       bool
		update       map[string]any
		addBlocker   bool // by the assigning write itself
		wantReceipts int
		wantTasks    int
	}{
		{name: "blocked", status: "todo", blocked: true, wantReceipts: 1},
		{name: "unblocked", status: "todo", wantTasks: 1},
		{name: "suppressed", status: "todo", update: map[string]any{"suppress_run": true}, wantReceipts: 1},
		{name: "blocked by the same write", status: "todo", addBlocker: true, wantReceipts: 1},
		{name: "backlog", status: "backlog", wantReceipts: 1},
		{name: "triage", status: "todo", triage: true, wantReceipts: 1},
	}
	writes := map[string]func(t *testing.T, id string, updates map[string]any){
		"single": func(t *testing.T, id string, updates map[string]any) {
			updateIssueForTest(t, id, updates).Want(http.StatusOK)
		},
		"batch": func(t *testing.T, id string, updates map[string]any) {
			testutil.Call(t, testHandler.BatchUpdateIssues, newRequest("POST", "/api/issues/batch-update?workspace_id="+testWorkspaceID, map[string]any{
				"issue_ids": []string{id}, "updates": updates,
			})).Want(http.StatusOK)
		},
	}
	for path, write := range writes {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				prerequisite := blockerTestIssue(t, map[string]any{"status": "todo"})
				body := map[string]any{"status": tc.status}
				if tc.blocked {
					body["blocked_by"] = []string{prerequisite.ID}
				}
				issue := blockerTestIssue(t, body)
				if tc.triage {
					dbfx.Exec(t, "UPDATE issue SET triage_state='pending' WHERE id=$1", issue.ID)
				}
				rule := createRule(t, issue.ID, agent, pgtype.UUID{}, service.WakeupInput{Kind: "event", Mode: "continuous", EventTypes: []string{"issue.assignee_changed"}, Instruction: "Follow the assignment"})
				updates := map[string]any{"assignee_type": "agent", "assignee_id": agent}
				for k, v := range tc.update {
					updates[k] = v
				}
				if tc.addBlocker {
					updates["blocked_by"] = []string{prerequisite.ID}
				}
				write(t, issue.ID, updates)
				if n := dbfx.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND processed_at IS NULL", rule); n != tc.wantReceipts {
					t.Errorf("captured %d receipts, want %d", n, tc.wantReceipts)
				}
				if n := queuedTaskCountFor(t, issue.ID, agent); n != tc.wantTasks {
					t.Errorf("queued %d runs, want %d", n, tc.wantTasks)
				}
			})
		}
	}
}
