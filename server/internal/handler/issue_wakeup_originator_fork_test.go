package handler

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestIssueWakeupOwnerRunWithoutHumanOriginator(t *testing.T) {
	issue := dbfx.Issue(t, "owner run wake")
	agent := dbfx.Agent(t, "owner run wake", testRuntimeID)
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN(SELECT id FROM issue_wakeup WHERE issue_id=$1)", issue)
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	task := dbfx.Task(t, agent, testutil.Cols{"runtime_id": testRuntimeID, "issue_id": issue})
	dbfx.Exec(t, "UPDATE agent_task_queue SET originator_user_id=NULL,status='running',started_at=now() WHERE id=$1", task)

	create := func(source string) *httptest.ResponseRecorder {
		req := withURLParam(newRequest("POST", "/", map[string]any{"kind": "at", "after_seconds": 600, "instruction": "check merge"}), "id", issue)
		req.Header.Set("X-Agent-ID", agent)
		req.Header.Set("X-Task-ID", task)
		if source != "" {
			req.Header.Set("X-Actor-Source", source)
		}
		rec := httptest.NewRecorder()
		testHandler.CreateIssueWakeup(rec, req)
		return rec
	}

	if rec := create("task_token"); rec.Code != 403 {
		t.Fatalf("unlisted agent got a wakeup: %d %s", rec.Code, rec.Body.String())
	}

	wakeupOwnerRunAgents[agent] = struct{}{}
	t.Cleanup(func() { delete(wakeupOwnerRunAgents, agent) })

	// A member credential that only claims the agent headers borrows nothing.
	if rec := create(""); rec.Code != 403 {
		t.Fatalf("member credential borrowed agent owner: %d %s", rec.Code, rec.Body.String())
	}

	rec := create("task_token")
	if rec.Code != 201 {
		t.Fatalf("listed owner run: %d %s", rec.Code, rec.Body.String())
	}
	var got db.IssueWakeup
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if uuidToString(got.CreatedBy) != testUserID || uuidToString(got.SourceTaskID) != task || uuidToString(got.AgentID) != agent {
		t.Fatalf("wakeup attribution: created_by=%s source=%s agent=%s", uuidToString(got.CreatedBy), uuidToString(got.SourceTaskID), uuidToString(got.AgentID))
	}

	// Updating an existing rule still needs a human originator.
	put := withURLParams(newRequest("PUT", "/", map[string]any{"kind": "at", "after_seconds": 900, "instruction": "rewrite"}), "id", issue, "wakeupID", uuidToString(got.ID))
	put.Header.Set("X-Agent-ID", agent)
	put.Header.Set("X-Task-ID", task)
	put.Header.Set("X-Actor-Source", "task_token")
	putRec := httptest.NewRecorder()
	testHandler.CreateIssueWakeup(putRec, put)
	if putRec.Code != 403 {
		t.Fatalf("owner run updated an existing wakeup: %d %s", putRec.Code, putRec.Body.String())
	}

	// A finished run lends nothing.
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", task)
	if rec := create("task_token"); rec.Code != 403 {
		t.Fatalf("terminal run got a wakeup: %d %s", rec.Code, rec.Body.String())
	}
}
