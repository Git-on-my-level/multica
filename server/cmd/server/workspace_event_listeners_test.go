package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type loggedWorkspaceEvent struct {
	Sequence      int64          `json:"sequence"`
	Type          string         `json:"type"`
	AggregateKind string         `json:"aggregate_kind"`
	AggregateID   string         `json:"aggregate_id"`
	ActorType     string         `json:"actor_type"`
	ActorID       string         `json:"actor_id"`
	Payload       map[string]any `json:"payload"`
}

// Writes through the HTTP API show up in GET /api/events in order, without
// the text that was written.
func TestWorkspaceEventsRecordIssueAndCommentWrites(t *testing.T) {
	bounds, err := db.New(testPool).GetWorkspaceEventBounds(context.Background(), util.MustParseUUID(testWorkspaceID))
	if err != nil {
		t.Fatal(err)
	}
	cursor := strconv.FormatInt(bounds.MaxSequence, 10)

	call := func(method, path string, body any, status int, out any) {
		t.Helper()
		resp := authRequest(t, method, path, body)
		if resp.StatusCode != status {
			resp.Body.Close()
			t.Fatalf("%s %s status = %d, want %d", method, path, resp.StatusCode, status)
		}
		if out == nil {
			resp.Body.Close()
			return
		}
		readJSON(t, resp, out)
	}
	var issue, comment struct {
		ID string `json:"id"`
	}
	call(http.MethodPost, "/api/issues?workspace_id="+testWorkspaceID, map[string]any{"title": "Secret event title"}, http.StatusCreated, &issue)
	t.Cleanup(func() { authRequest(t, http.MethodDelete, "/api/issues/"+issue.ID, nil).Body.Close() })
	call(http.MethodPut, "/api/issues/"+issue.ID, map[string]any{"title": "Secret event title, edited"}, http.StatusOK, nil)
	call(http.MethodPost, "/api/issues/"+issue.ID+"/comments", map[string]any{"content": "Secret event comment"}, http.StatusCreated, &comment)
	call(http.MethodPut, "/api/comments/"+comment.ID, map[string]any{"content": "Secret event comment, edited"}, http.StatusOK, nil)
	call(http.MethodDelete, "/api/comments/"+comment.ID, nil, http.StatusNoContent, nil)

	var page struct {
		Events []loggedWorkspaceEvent `json:"events"`
	}
	call(http.MethodGet, "/api/events?limit=500&cursor="+cursor, nil, http.StatusOK, &page)
	want := []string{
		protocol.EventIssueCreated, protocol.EventIssueUpdated,
		protocol.EventCommentCreated, protocol.EventCommentUpdated, protocol.EventCommentDeleted,
	}
	var last int64
	for _, event := range page.Events {
		if event.AggregateID != issue.ID && event.AggregateID != comment.ID {
			continue
		}
		if event.Sequence <= last {
			t.Errorf("sequence %d follows %d", event.Sequence, last)
		}
		last = event.Sequence
		if event.ActorType != "member" || event.ActorID != testUserID {
			t.Errorf("%s actor = %s/%s, want the test user", event.Type, event.ActorType, event.ActorID)
		}
		if event.AggregateKind == "comment" && event.Payload["issue_id"] != issue.ID {
			t.Errorf("%s payload = %v, want issue_id %s", event.Type, event.Payload, issue.ID)
		}
		if event.AggregateKind == "issue" && event.Payload["status"] == nil {
			t.Errorf("%s payload = %v, want a status", event.Type, event.Payload)
		}
		if body, _ := json.Marshal(event.Payload); strings.Contains(string(body), "Secret event") {
			t.Errorf("%s payload holds user text: %s", event.Type, body)
		}
		if len(want) > 0 && event.Type == want[0] {
			want = want[1:]
		}
	}
	if len(want) != 0 {
		t.Fatalf("events missing or out of order, from %s on: %+v", want[0], page.Events)
	}
}

// Services publish issues as maps and handlers as structs; both record the
// same event. Anything without a usable id or over the limit is not recorded.
func TestWorkspaceEventParams(t *testing.T) {
	const issueID = "11111111-1111-4111-8111-111111111111"
	row := db.Issue{ID: util.MustParseUUID(issueID), WorkspaceID: util.MustParseUUID(testWorkspaceID), Status: "todo", Priority: "high", Number: 7}
	event := func(issue any) events.Event {
		return events.Event{Type: protocol.EventIssueUpdated, WorkspaceID: testWorkspaceID, ActorType: "system", Payload: map[string]any{"issue": issue}}
	}
	for name, issue := range map[string]any{
		"response": handler.IssueResponse{ID: issueID, Status: "todo", Priority: "high", Number: 7, Title: "text"},
		"map":      service.IssueToMap(row, "MUL"),
	} {
		params, err := workspaceEventParams(event(issue))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := string(params.Payload); got != `{"number":7,"priority":"high","status":"todo"}` {
			t.Errorf("%s: payload = %s", name, got)
		}
		if util.UUIDToString(params.AggregateID) != issueID || params.AggregateKind != "issue" || params.ActorID.Valid || params.SourceID == "" {
			t.Errorf("%s: params = %+v", name, params)
		}
	}
	for name, e := range map[string]events.Event{
		"no issue":  event(nil),
		"bad id":    event(map[string]any{"id": "nope"}),
		"too large": event(map[string]any{"id": issueID, "status": strings.Repeat("x", maxWorkspaceEventPayloadBytes)}),
	} {
		if _, err := workspaceEventParams(e); err == nil {
			t.Errorf("%s: recorded, want an error", name)
		}
	}
}
