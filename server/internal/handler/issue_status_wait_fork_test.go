package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func putStatusWait(t *testing.T, issue, status, condition string, want int) IssueResponse {
	t.Helper()
	req := withURLParam(newRequest(http.MethodPut, "/api/issues/"+issue+"/wait",
		map[string]any{"status": status, "wait_condition": condition}), "id", issue)
	response := testutil.Call(t, testHandler.UpdateIssueWait, req).Want(want)
	var result IssueResponse
	if want == http.StatusOK {
		response.JSON(&result)
	}
	return result
}

func TestTypedIssueWaitWritesStatusAndWakeupTogether(t *testing.T) {
	createTestCustomStatus(t, "waiting", "started")
	agent := dbfx.Agent(t, "typed wait", testRuntimeID)
	issue := dbfx.Issue(t, "typed wait", testutil.Cols{"status": "in_progress",
		"assignee_type": "agent", "assignee_id": agent})
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue)

	updateIssueForTest(t, issue, map[string]any{"status": "blocked"}).Want(http.StatusBadRequest)
	updateIssueForTest(t, issue, map[string]any{"status": "waiting"}).Want(http.StatusBadRequest)
	putStatusWait(t, issue, "waiting", "time:2020-01-01T00:00:00Z", http.StatusBadRequest)
	if dbfx.Count(t, "SELECT count(*) FROM issue WHERE id=$1 AND status='in_progress'", issue) != 1 ||
		dbfx.Count(t, "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1", issue) != 0 {
		t.Fatal("refused wait changed the issue or registered a wakeup")
	}

	condition := "time:" + time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	result := putStatusWait(t, issue, "waiting", condition, http.StatusOK)
	if result.Status != "waiting" ||
		dbfx.Count(t, `SELECT count(*) FROM issue i JOIN issue_wakeup w
			ON w.id::text=i.metadata->>'typed_wait_wakeup_id'
			WHERE i.id=$1 AND w.agent_id=$2 AND w.enabled AND w.kind='at'
			AND i.metadata->>'typed_wait_condition'=$3`, issue, agent, condition) != 1 {
		t.Fatal("the committed issue and wakeup are not bound")
	}
	if dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", issue) != 0 {
		t.Fatal("entering a typed wait queued a run")
	}
	putStatusWait(t, issue, "waiting", condition, http.StatusBadRequest)
	updateIssueForTest(t, issue, map[string]any{"status": "in_progress", "suppress_run": true}).Want(http.StatusOK)
	if dbfx.Count(t, "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1 AND enabled", issue) != 0 ||
		dbfx.Count(t, "SELECT count(*) FROM issue WHERE id=$1 AND metadata ? 'typed_wait_wakeup_id'", issue) != 0 {
		t.Fatal("leaving the wait kept a stale subscription")
	}
}

func TestTypedIssueWaitRejectsSatisfiedLinkedPR(t *testing.T) {
	createTestCustomStatus(t, "waiting", "started")
	agent := dbfx.Agent(t, "typed wait PR", testRuntimeID)
	issue := dbfx.Issue(t, "typed wait PR", testutil.Cols{"status": "in_progress",
		"assignee_type": "agent", "assignee_id": agent})
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	linkMergedGitHubPRForTest(t, issue, "typed-wait")
	putStatusWait(t, issue, "waiting", "pr:acme/typed-wait#1:merged", http.StatusBadRequest)
	putStatusWait(t, issue, "waiting", "pr:acme/another-repo#1:merged", http.StatusBadRequest)
	if dbfx.Count(t, "SELECT count(*) FROM issue WHERE id=$1 AND status='in_progress'", issue) != 1 ||
		dbfx.Count(t, "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1", issue) != 0 {
		t.Fatal("refused PR wait changed the issue or registered a wakeup")
	}
}
