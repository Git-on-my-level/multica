package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestResumeQueriesRequireLiteralHermesUnknownExecution(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	agentID, runtimeID, _ := createRuntimeGuardAgent(t, ctx)
	for _, tc := range []struct {
		name      string
		errText   string
		resumable bool
	}{
		{
			name:      "exact Hermes refusal",
			errText:   `hermes could not switch to model "glm-5.4": session/set_model: Internal error (code=-32603, data={"details":"unknown_execution"})`,
			resumable: false,
		},
		{name: "words separated by a space", errText: "unknown execution", resumable: true},
		{name: "underscore is not a wildcard", errText: "unknown execution_mode", resumable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issue := dbfx.Issue(t, "hermes unknown execution resume guard")
			chat := dbfx.ChatSession(t, agentID)
			doc := createDocForTest(t).ID
			for column, id := range map[string]string{"issue_id": issue, "chat_session_id": chat, "doc_id": doc} {
				dbfx.Task(t, agentID, testutil.Cols{
					column: id, "runtime_id": runtimeID, "session_id": "prior", "status": "failed",
					"failure_reason": "agent_error.provider_server_error", "error": tc.errText,
					"completed_at": testutil.Raw("now()"),
				})
			}
			check := func(scope, session string, err error) {
				t.Helper()
				if !tc.resumable && errors.Is(err, pgx.ErrNoRows) {
					return
				}
				if !tc.resumable || err != nil || session != "prior" {
					t.Errorf("%s session=%q, err=%v, want resumable=%v", scope, session, err, tc.resumable)
				}
			}
			issueRow, err := testHandler.Queries.GetLastTaskSession(ctx, db.GetLastTaskSessionParams{AgentID: parseUUID(agentID), IssueID: parseUUID(issue)})
			check("issue", issueRow.SessionID.String, err)
			chatRow, err := testHandler.Queries.GetLastChatTaskSession(ctx, db.GetLastChatTaskSessionParams{ChatSessionID: parseUUID(chat)})
			check("chat", chatRow.SessionID.String, err)
			docRow, err := testHandler.Queries.GetLastDocTaskSession(ctx, db.GetLastDocTaskSessionParams{AgentID: parseUUID(agentID), DocID: parseUUID(doc)})
			check("doc", docRow.SessionID.String, err)
		})
	}
}
