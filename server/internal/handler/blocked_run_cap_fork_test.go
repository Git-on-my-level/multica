package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// On a capped issue an agent's mention and rerun are refused with the cap's
// reason code; a member's comment goes through and lifts the cap.
func TestBlockedRunCapOverHTTP(t *testing.T) {
	previous := testHandler.TaskService.BlockedRunCap
	testHandler.TaskService.BlockedRunCap = 3
	t.Cleanup(func() { testHandler.TaskService.BlockedRunCap = previous })

	agentID := createHandlerTestAgent(t, "blocked-cap-target", nil)
	actorID := createHandlerTestAgent(t, "blocked-cap-actor", nil)
	issueID := dbfx.Issue(t, "capped", testutil.Cols{"status": "blocked", "assignee_type": "agent", "assignee_id": agentID})
	dbfx.Cleanup(t, testutil.DeleteTasksWhere("issue_id=$1"), issueID)
	dbfx.Cleanup(t, "DELETE FROM comment WHERE issue_id=$1", issueID)
	for range 3 {
		dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": handlerTestRuntimeID(t), "status": "completed",
			"started_at": testutil.Raw("clock_timestamp()"), "completed_at": testutil.Raw("clock_timestamp()")})
	}
	actorTask := createHandlerTestTaskForAgentOnIssue(t, actorID, issueID)
	queued := func() int {
		return dbfx.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued'", issueID, agentID)
	}
	mention := map[string]any{"content": "[@target](mention://agent/" + agentID + ") please continue"}

	rerun := withURLParam(agentRequest(http.MethodPost, "/api/issues/"+issueID+"/rerun", map[string]any{}, actorID, actorTask), "id", issueID)
	refused := testutil.Call(t, testHandler.RerunIssue, rerun).Want(http.StatusForbidden)
	if code := readReasonCode(t, refused.Body.Bytes()); code != string(dispatch.ReasonNoProgressRunCap) {
		t.Fatalf("rerun reason_code = %q", code)
	}
	postAgentComment(t, issueID, actorID, actorTask, mention)
	if n := queued(); n != 0 {
		t.Fatalf("automatic work queued %d runs on the capped issue", n)
	}

	member := withURLParam(newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", mention), "id", issueID)
	testutil.Call(t, testHandler.CreateComment, member).Want(http.StatusCreated)
	if n := queued(); n != 1 {
		t.Fatalf("the member's comment queued %d runs, want 1", n)
	}
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='cancelled' WHERE issue_id=$1 AND agent_id=$2 AND status='queued'", issueID, agentID)
	postAgentComment(t, issueID, actorID, actorTask, mention)
	if n := queued(); n != 1 {
		t.Fatalf("after the member's comment an agent mention queued %d runs, want 1", n)
	}
}
