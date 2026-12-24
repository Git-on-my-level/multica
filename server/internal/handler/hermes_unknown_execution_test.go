package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestResumeQueriesExcludeHermesUnknownExecution(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	agentID, runtimeID := mul8188Agent(t)
	const errText = `hermes could not switch to model "glm-5.4": session/set_model: Internal error (code=-32603, data={"details":"unknown_execution"})`

	t.Run("issue", func(t *testing.T) {
		issueID := dbfx.Issue(t, "hermes unknown execution resume guard")
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":     runtimeID,
			"issue_id":       issueID,
			"status":         "failed",
			"session_id":     "ses_hermes_unknown_issue",
			"failure_reason": "agent_error.provider_server_error",
			"error":          errText,
			"started_at":     testutil.Raw("now()"),
			"completed_at":   testutil.Raw("now()"),
		})
		if got, ok := lastIssueSession(t, agentID, issueID); ok && got == "ses_hermes_unknown_issue" {
			t.Fatal("the session Hermes refuses is still offered as the issue resume pointer")
		}
	})

	t.Run("chat", func(t *testing.T) {
		chatSessionID := dbfx.ChatSession(t, agentID, testutil.Cols{"runtime_id": runtimeID})
		dbfx.Task(t, agentID, testutil.Cols{
			"runtime_id":      runtimeID,
			"chat_session_id": chatSessionID,
			"status":          "failed",
			"session_id":      "ses_hermes_unknown_chat",
			"failure_reason":  "agent_error.provider_server_error",
			"error":           errText,
			"started_at":      testutil.Raw("now()"),
			"completed_at":    testutil.Raw("now()"),
		})
		got, err := testHandler.Queries.GetLastChatTaskSession(context.Background(), db.GetLastChatTaskSessionParams{
			ChatSessionID: parseUUID(chatSessionID),
		})
		if err == nil && got.SessionID.String == "ses_hermes_unknown_chat" {
			t.Fatal("the session Hermes refuses is still offered as the chat resume pointer")
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("GetLastChatTaskSession: %v", err)
		}
	})
}
