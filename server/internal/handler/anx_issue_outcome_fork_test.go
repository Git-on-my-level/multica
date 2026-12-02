package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestANXWaitWebhookAuthenticatesAndDeduplicates(t *testing.T) {
	issue, unbound := dbfx.Issue(t, "ANX outcome"), dbfx.Issue(t, "unbound issue")
	var identifier string
	dbfx.QueryRow(t, `SELECT 'issue:'||w.issue_prefix||'-'||i.number FROM issue i
		JOIN workspace w ON w.id=i.workspace_id WHERE i.id=$1`, issue).Scan(&identifier)
	h := &Handler{TxStarter: testHandler.TxStarter}
	agent := dbfx.Agent(t, "ANX wake target", testRuntimeID)
	dbfx.Cleanup(t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	dbfx.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue)
	ctx := context.Background()
	svc := service.IssueWakeupService{Tasks: testHandler.TaskService}
	rule, err := svc.Create(ctx, parseUUID(issue), parseUUID(testUserID), pgtype.UUID{}, service.WakeupInput{
		AgentID: agent, Kind: "event", Instruction: "Read the outcome.",
		Condition: json.RawMessage(`{"type":"anx_outcome","ask_id":"event:ev_waiting"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.Repeat("k", 64)
	if err := h.ConfigureANXWaitWebhook(testWorkspaceID, secret); err != nil {
		t.Fatal(err)
	}
	send := func(status, response string, stamp time.Time, key string, want int) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"ask_id": "event:ev_waiting", "status": status, "response_event_id": response,
			"blocked_issues": []string{identifier}, "response_text": "do not persist",
		})
		if err != nil {
			t.Fatal(err)
		}
		timestamp := strconv.FormatInt(stamp.Unix(), 10)
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(timestamp + "."))
		mac.Write(raw)
		req := httptest.NewRequest(http.MethodPost, "/api/webhooks/anx", strings.NewReader(string(raw)))
		req.Header.Set("X-ANX-Timestamp", timestamp)
		req.Header.Set("X-ANX-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("Idempotency-Key", "sub_test.ev_waiting")
		testutil.Call(t, h.HandleANXWaitWebhook, req).Want(want)
	}
	now := time.Now()
	send("answered", "ev_forged", now, "other key", http.StatusUnauthorized)
	send("answered", "ev_stale", now.Add(-time.Hour), secret, http.StatusUnauthorized)
	send("needs_context", "ev_context", now, secret, http.StatusNoContent)
	if dbfx.Count(t, "SELECT count(*) FROM anx_issue_outcome WHERE issue_id=$1", issue) != 0 {
		t.Fatal("an unauthenticated or nonterminal outcome was recorded")
	}
	if err := svc.TickWorkspaces(ctx, parseUUID(testWorkspaceID)); err != nil {
		t.Fatal(err)
	}
	if dbfx.Count(t, "SELECT count(*) FROM issue_wakeup WHERE id=$1 AND next_fire_at IS NULL", uuidToString(rule.ID)) != 1 {
		t.Fatal("an unresolved ANX wait must sleep until delivery")
	}
	send("expired", "ev_expired", now, secret, http.StatusNoContent)
	send("expired", "ev_expired", now, secret, http.StatusNoContent)
	if dbfx.Count(t, `SELECT count(*) FROM anx_issue_outcome WHERE issue_id=$1
		AND response_event_id='ev_expired' AND status='expired'`, issue) != 1 ||
		dbfx.Count(t, "SELECT count(*) FROM anx_issue_outcome WHERE issue_id=$1", unbound) != 0 {
		t.Fatal("terminal outcome was not deduplicated and scoped")
	}
	for range 2 {
		if err := svc.TickWorkspaces(ctx, parseUUID(testWorkspaceID)); err != nil {
			t.Fatal(err)
		}
	}
	if dbfx.Count(t, `SELECT count(*) FROM agent_task_queue
		WHERE issue_id=$1 AND context->>'wakeup_id'=$2`, issue, uuidToString(rule.ID)) != 1 {
		t.Fatal("a signed expired outcome must queue exactly one wakeup run")
	}
}
