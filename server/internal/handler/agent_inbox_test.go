package handler

import (
	"net/http"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestAgentInboxListsAndReadsOnlyItsOwnNotifications(t *testing.T) {
	f := newInboxWriteFixture(t)
	taskID := dbfx.Task(t, f.agentID, testutil.Cols{
		"runtime_id": f.runtimeID, "status": "running",
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
	token := inboxTaskCredential(t, taskID, f.agentID, f.workspaceID, testUserID)
	agentItem := dbfx.Insert(t, "inbox_item", testutil.Cols{
		"workspace_id": f.workspaceID, "issue_id": f.issueID, "recipient_type": "agent", "recipient_id": f.agentID,
		"type": "mentioned", "severity": "info", "title": "FYI for the agent", "body": "The rollout is next week.",
	})
	memberItem := f.item(t)
	endpoint := func(method, path string, body any) *http.Request {
		req := inboxRequest(method, path, f.workspaceID)
		return testutil.WithHeaders(req, "Authorization", "Bearer "+token)
	}
	listReq := endpoint(http.MethodGet, "/api/agent/inbox", nil)
	var items []InboxItemResponse
	testutil.Call(t, serveInboxEndpoint(func(h *Handler, w http.ResponseWriter, r *http.Request) { h.ListAgentInbox(w, r) }), listReq).Want(http.StatusOK).JSON(&items)
	if len(items) != 1 || items[0].ID != agentItem || items[0].RecipientType != "agent" {
		t.Fatalf("agent inbox items = %+v, want only %s", items, agentItem)
	}
	countReq := endpoint(http.MethodGet, "/api/agent/inbox/unread-count", nil)
	var count map[string]int64
	testutil.Call(t, serveInboxEndpoint(func(h *Handler, w http.ResponseWriter, r *http.Request) { h.CountAgentInbox(w, r) }), countReq).Want(http.StatusOK).JSON(&count)
	if count["count"] != 1 {
		t.Fatalf("agent unread count = %d, want 1", count["count"])
	}

	foreignReq := endpoint(http.MethodPost, "/api/agent/inbox/"+memberItem+"/read", nil)
	foreignReq = withURLParam(foreignReq, "id", memberItem)
	testutil.Call(t, serveInboxEndpoint(func(h *Handler, w http.ResponseWriter, r *http.Request) { h.MarkAgentInboxRead(w, r) }), foreignReq).Want(http.StatusNotFound)
	if state := loadInboxItemState(t, memberItem); state != (inboxItemState{}) {
		t.Fatalf("agent read changed the member inbox item: %+v", state)
	}

	readReq := endpoint(http.MethodPost, "/api/agent/inbox/"+agentItem+"/read", nil)
	readReq = withURLParam(readReq, "id", agentItem)
	testutil.Call(t, serveInboxEndpoint(func(h *Handler, w http.ResponseWriter, r *http.Request) { h.MarkAgentInboxRead(w, r) }), readReq).Want(http.StatusOK)
	if state := loadInboxItemState(t, agentItem); !state.read {
		t.Fatalf("agent inbox item remained unread: %+v", state)
	}
}
