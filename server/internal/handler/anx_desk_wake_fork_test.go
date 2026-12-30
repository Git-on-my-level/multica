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
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const deskTestToken = "anxd_test"

var deskTestSecret = strings.Repeat("d", 64)

type deskFixture struct {
	t           *testing.T
	h           *Handler
	svc         service.IssueWakeupService
	issue, rule string
	ask         string
	// detail and status are what the mock Desk serves next.
	detail string
	status int
	pulls  int
}

func newDeskFixture(t *testing.T, ask string) *deskFixture {
	t.Helper()
	f := &deskFixture{t: t, ask: ask, status: http.StatusOK,
		h:   &Handler{TxStarter: testHandler.TxStarter},
		svc: service.IssueWakeupService{Tasks: testHandler.TaskService}}
	desk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.pulls++
		if r.Method != http.MethodGet || r.URL.Path != "/v2/ws_test/asks/"+ask || r.Header.Get("Authorization") != "Bearer "+deskTestToken {
			t.Errorf("unexpected Desk request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.detail))
	}))
	t.Cleanup(desk.Close)
	if err := f.h.ConfigureANXWaitWebhook(testWorkspaceID, strings.Repeat("k", 64)); err != nil {
		t.Fatal(err)
	}
	if err := f.h.ConfigureANXDesk(desk.URL, deskTestToken, deskTestSecret); err != nil {
		t.Fatal(err)
	}
	dbfx.Cleanup(t, "DELETE FROM anx_issue_outcome WHERE workspace_id=$1 AND ask_id=$2", testWorkspaceID, ask)
	f.issue, f.rule = f.wait()
	return f
}

// wait registers a typed wait on a fresh issue.
func (f *deskFixture) wait() (issue, rule string) {
	f.t.Helper()
	ctx := context.Background()
	issue = dbfx.Issue(f.t, "Desk wait")
	agent := dbfx.Agent(f.t, "Desk target "+issue, testRuntimeID)
	dbfx.Cleanup(f.t, "DELETE FROM issue_wakeup WHERE issue_id=$1", issue)
	dbfx.Cleanup(f.t, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE issue_id=$1)", issue)
	dbfx.Cleanup(f.t, "DELETE FROM agent_task_queue WHERE issue_id=$1", issue)
	tx, err := f.h.TxStarter.Begin(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := testHandler.Queries.WithTx(tx)
	bound, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: parseUUID(issue), WorkspaceID: parseUUID(testWorkspaceID)})
	if err != nil {
		f.t.Fatal(err)
	}
	bound.AssigneeType, bound.AssigneeID = pgtype.Text{String: "agent", Valid: true}, parseUUID(agent)
	saved, _, err := f.svc.RegisterStatusWait(ctx, tx, q, bound, parseUUID(testUserID), pgtype.UUID{}, "anx:"+f.ask)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		f.t.Fatal(err)
	}
	return issue, uuidToString(saved.ID)
}

func (f *deskFixture) request(kind, delivery string, version int, stamp time.Time, secret string, extra map[string]any) *http.Request {
	f.t.Helper()
	payload := map[string]any{"schema": "anx.desk.wake.v2", "delivery_id": delivery, "seq": version,
		"workspace_id": "ws_test", "thread_id": f.ask, "ask_id": f.ask, "kind": kind, "version": version,
		"proposal_revision": 1, "occurred_at": "2026-12-30T21:00:00Z"}
	for key, value := range extra {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		f.t.Fatal(err)
	}
	timestamp := strconv.FormatInt(stamp.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(raw)
	req := httptest.NewRequest(http.MethodPost, "/api/webhooks/anx", strings.NewReader(string(raw)))
	req.Header.Set("X-ANX-Timestamp", timestamp)
	req.Header.Set("X-ANX-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-ANX-Delivery", delivery)
	return req
}

func (f *deskFixture) send(kind, delivery string, version, want int) {
	f.t.Helper()
	testutil.Call(f.t, f.h.HandleANXWaitWebhook, f.request(kind, delivery, version, time.Now(), deskTestSecret, nil)).Want(want)
}

func (f *deskFixture) tick() {
	f.t.Helper()
	if err := f.svc.TickWorkspaces(context.Background(), parseUUID(testWorkspaceID)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *deskFixture) count(want int, what, query string, args ...any) {
	f.t.Helper()
	if got := dbfx.Count(f.t, query, args...); got != want {
		f.t.Fatalf("%s: got %d, want %d", what, got, want)
	}
}

func (f *deskFixture) tasks(want int, noteContains string) {
	f.t.Helper()
	f.count(want, "runs mentioning "+noteContains, `SELECT count(*) FROM agent_task_queue
		WHERE issue_id=$1 AND position($2 in handoff_note)>0`, f.issue, noteContains)
}

func (f *deskFixture) armed(want int) {
	f.t.Helper()
	f.count(want, "armed waits", "SELECT count(*) FROM issue_wakeup WHERE id=$1 AND enabled", f.rule)
}

func answeredThread(ask string, version int, option, text, comment, at string) string {
	raw, _ := json.Marshal(map[string]any{"workspace_id": "ws_test", "thread_id": ask, "ask_id": ask,
		"version": version, "proposal_revision": 1, "closed_at": at, "close_reason": "answered",
		"answers": []any{map[string]any{"option_id": option, "response_text": text, "comment": comment,
			"proposal_revision": 1, "assurance": 3, "human": "user_123", "created_at": at}}})
	return string(raw)
}

func TestDeskWakeAuthentication(t *testing.T) {
	f := newDeskFixture(t, "0b9f8a52-1111-4c4c-9a9a-000000000001")
	f.detail = answeredThread(f.ask, 2, "opt_b", "option_b", "", "2026-12-30T21:00:00Z")
	now := time.Now()
	for name, req := range map[string]*http.Request{
		"wrong key": f.request("decide", "d-1", 2, now, strings.Repeat("x", 64), nil),
		"v1 key":    f.request("decide", "d-1", 2, now, strings.Repeat("k", 64), nil),
		"stale":     f.request("decide", "d-1", 2, now.Add(-time.Hour), deskTestSecret, nil),
		"future":    f.request("decide", "d-1", 2, now.Add(time.Hour), deskTestSecret, nil),
	} {
		t.Run(name, func(t *testing.T) {
			testutil.Call(t, f.h.HandleANXWaitWebhook, req).Want(http.StatusUnauthorized)
		})
	}
	swapped := f.request("decide", "d-1", 2, now, deskTestSecret, nil)
	swapped.Header.Set("X-ANX-Delivery", "d-other")
	testutil.Call(t, f.h.HandleANXWaitWebhook, swapped).Want(http.StatusBadRequest)
	f.send("note", "d-1", 2, http.StatusBadRequest)
	if f.pulls != 0 {
		t.Fatalf("a refused wake pulled from Desk %d times", f.pulls)
	}
	f.count(0, "outcomes", "SELECT count(*) FROM anx_issue_outcome WHERE ask_id=$1", f.ask)
	f.send("decide", "d-1", 2, http.StatusNoContent)
	f.count(1, "outcomes", "SELECT count(*) FROM anx_issue_outcome WHERE ask_id=$1", f.ask)
}

func TestDeskDecideSettlesWaitOnce(t *testing.T) {
	f := newDeskFixture(t, "th_decide")
	// Desk is down, so the delivery must be retried rather than lost.
	f.status = http.StatusBadGateway
	f.send("decide", "d-1", 3, http.StatusServiceUnavailable)
	f.status = http.StatusOK
	// A lagging read must not stand in for the hinted version.
	f.detail = answeredThread(f.ask, 2, "opt_a", "stale", "", "2026-12-30T20:00:00Z")
	f.send("decide", "d-1", 3, http.StatusServiceUnavailable)
	f.armed(1)

	f.detail = answeredThread(f.ask, 3, "opt_b", "option_b", "Go ahead after 5pm", "2026-12-30T21:00:00Z")
	f.send("decide", "d-1", 3, http.StatusNoContent)
	f.send("decide", "d-1", 3, http.StatusNoContent)
	f.tick()
	f.tick()
	f.armed(0)
	f.count(1, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
	f.count(1, "typed answers", `SELECT count(*) FROM agent_task_queue t,
		jsonb_path_query(t.context, '$.wakeup_evidence.facts[*].payload.observed') o
		WHERE t.issue_id=$1 AND o->>'status'='answered' AND o->'answer'->>'option_id'='opt_b'
		AND o->'answer'->>'response_text'='option_b' AND o->'answer'->>'comment'='Go ahead after 5pm'
		AND o->'answer'->>'proposal_revision'='1' AND o->'answer'->>'assurance'='3'`, f.issue)
	// A late retry after the wait fired is also a no-op.
	f.send("decide", "d-1", 3, http.StatusNoContent)
	f.count(1, "wakeups", "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1", f.issue)
}

func TestDeskCorrectionUpdatesOutcome(t *testing.T) {
	f := newDeskFixture(t, "th_correct")
	f.detail = answeredThread(f.ask, 3, "opt_a", "option_a", "", "2026-12-30T21:00:00Z")
	f.send("decide", "d-1", 3, http.StatusNoContent)
	f.detail = answeredThread(f.ask, 5, "opt_b", "option_b", "", "2026-12-30T21:05:00Z")
	f.send("answer.corrected", "d-2", 5, http.StatusNoContent)
	// Corrected before the wait fired: the agent sees only the final answer.
	f.tick()
	f.count(1, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
	f.tasks(1, "opt_b")
	f.tasks(0, "opt_a")

	// Corrected again after it fired: the agent gets one new wakeup.
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1", f.issue)
	f.detail = answeredThread(f.ask, 7, "opt_c", "option_c", "", "2026-12-30T21:10:00Z")
	f.send("answer.corrected", "d-3", 7, http.StatusNoContent)
	f.send("answer.corrected", "d-3", 7, http.StatusNoContent)
	f.tick()
	f.tick()
	f.tasks(1, "opt_c")
	f.count(2, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
	f.count(1, "stored outcome", `SELECT count(*) FROM anx_issue_outcome
		WHERE ask_id=$1 AND outcome::jsonb->'answer'->>'option_id'='opt_c'`, f.ask)
}

func TestDeskReplyWakesAgentAndKeepsWait(t *testing.T) {
	f := newDeskFixture(t, "th_reply")
	// The detail view nests the summary and names entries for display.
	f.detail = `{"thread":{"thread_id":"th_reply","version":3},"resolved_at":null,"entries":[
		{"kind":"proposal","created_at":"2026-12-30T20:00:00Z","actor":{"id":"a","kind":"agent"}},
		{"kind":"message","body":"Which host is this?","created_at":"2026-12-30T21:00:00Z","actor":{"id":"user_123","kind":"human"}},
		{"kind":"message","body":"Agent text","created_at":"2026-12-30T21:01:00Z","actor":{"id":"a","kind":"agent"}},
		{"kind":"message","body":"A later question","created_at":"2026-12-30T21:02:00Z","actor":{"id":"user_123","kind":"human"}}]}`
	f.send("reply", "r-1", 2, http.StatusNoContent)
	f.send("reply", "r-1", 2, http.StatusNoContent)
	f.tick()
	f.send("reply", "r-1", 2, http.StatusNoContent)
	f.tick()
	f.tasks(1, "Which host is this?")
	f.tasks(0, "A later question")
	f.count(1, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
	f.count(0, "outcomes", "SELECT count(*) FROM anx_issue_outcome WHERE ask_id=$1", f.ask)
	f.armed(1)

	// The wait still settles on the decision that follows.
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1", f.issue)
	f.detail = `{"thread":{"thread_id":"th_reply","version":6},"resolved_at":"2026-12-30T22:00:00Z","entries":[
		{"kind":"message","body":"Which host is this?","actor":{"id":"user_123","kind":"human"}},
		{"kind":"decision","chosen_text":"option_b","option_id":"opt_b","assurance":"direct",
		 "created_at":"2026-12-30T22:00:00Z","actor":{"id":"user_123","kind":"human"}}]}`
	f.send("decide", "d-1", 6, http.StatusNoContent)
	f.tick()
	f.tasks(1, "opt_b")
	f.armed(0)
}

func TestDeskResolveIsNotAnAnswer(t *testing.T) {
	f := newDeskFixture(t, "th_resolve")
	f.detail = `{"thread_id":"th_resolve","version":2,"closed_at":"2026-12-30T21:00:00Z","close_reason":"resolve"}`
	f.send("resolve", "d-1", 2, http.StatusNoContent)
	f.tick()
	f.count(1, "undecided outcomes", `SELECT count(*) FROM anx_issue_outcome
		WHERE ask_id=$1 AND status='withdrawn' AND NOT outcome::jsonb ? 'answer'`, f.ask)
	f.tasks(1, "withdrawn")
	f.armed(0)
}

func TestDeskReopenClearsOutcome(t *testing.T) {
	f := newDeskFixture(t, "th_reopen")
	decided := answeredThread(f.ask, 2, "opt_a", "option_a", "", "2026-12-30T21:00:00Z")
	reopened := `{"thread_id":"th_reopen","version":3,"closed_at":null}`
	f.detail = decided
	f.send("decide", "d-1", 2, http.StatusNoContent)
	// Reopened before the wait fired: it goes back to sleep.
	f.detail = reopened
	f.send("reopen", "o-1", 3, http.StatusNoContent)
	f.tick()
	f.armed(1)
	f.count(0, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
	// The first decision's retry now reads the reopened thread.
	f.send("decide", "d-1", 2, http.StatusNoContent)
	f.count(1, "open outcomes", `SELECT count(*) FROM anx_issue_outcome
		WHERE ask_id=$1 AND outcome::jsonb @> '{"version":3,"closed":false}'`, f.ask)

	f.detail = answeredThread(f.ask, 4, "opt_b", "option_b", "", "2026-12-30T21:10:00Z")
	f.send("decide", "d-2", 4, http.StatusNoContent)
	f.tick()
	f.tasks(1, "opt_b")
	// Reopened after it fired: the agent learns its answer no longer stands.
	dbfx.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE issue_id=$1", f.issue)
	f.detail = `{"thread_id":"th_reopen","version":5,"closed_at":null}`
	f.send("reopen", "o-2", 5, http.StatusNoContent)
	f.send("reopen", "o-2", 5, http.StatusNoContent)
	f.tick()
	f.tasks(1, "reopened Desk ask")
}

func TestDeskWakeWithoutPull(t *testing.T) {
	f := newDeskFixture(t, "th_embedded")
	f.h.anxWaitWebhook.desk = anxDesk{}
	shared := strings.Repeat("k", 64)
	call := func(extra map[string]any, want int) {
		t.Helper()
		testutil.Call(t, f.h.HandleANXWaitWebhook, f.request("decide", "d-1", 2, time.Now(), shared, extra)).Want(want)
	}
	call(nil, http.StatusServiceUnavailable)
	call(map[string]any{"answer": map[string]any{"response_text": "option_b", "option_id": "opt_b", "assurance": 3}}, http.StatusNoContent)
	f.tick()
	f.tasks(1, "opt_b")
	if f.pulls != 0 {
		t.Fatal("an unconfigured Desk was pulled")
	}
}

func TestDeskThreadCurrentAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		detail, kind, want string
		fail               bool
	}{
		"latest correction wins": {kind: "answer.corrected", want: "new", detail: `{"closed_at":"2026-12-30T21:00:00Z","close_reason":"answered","answers":[
			{"response_text":"old","assurance":3,"created_at":"2026-12-30T20:00:00Z"},
			{"response_text":"new","assurance":3,"created_at":"2026-12-30T21:00:00Z"}]}`},
		"direct beats relayed": {kind: "decide", want: "direct", detail: `{"closed_at":"2026-12-30T21:00:00Z","answers":[
			{"response_text":"direct","assurance":3,"created_at":"2026-12-30T20:00:00Z"},
			{"response_text":"relayed","assurance":1,"created_at":"2026-12-30T21:00:00Z"}]}`},
		"open thread has no answer": {kind: "decide", detail: `{"closed_at":null,"answers":[{"response_text":"old","assurance":3}]}`},
		"journal decision before a reopen is stale": {kind: "resolve", detail: `{"resolved_at":"2026-12-30T21:00:00Z","entries":[
			{"kind":"decision","chosen_text":"old","assurance":"direct"},{"kind":"system","subtype":"reopen"},{"kind":"system","subtype":"resolve"}]}`},
		"unreadable answer is an error": {kind: "decide", fail: true, detail: `{"closed_at":"2026-12-30T21:00:00Z","close_reason":"answered"}`},
	} {
		t.Run(name, func(t *testing.T) {
			var thread deskThread
			if err := json.Unmarshal([]byte(tc.detail), &thread); err != nil {
				t.Fatal(err)
			}
			state, err := thread.flatten().state(tc.kind)
			if (err != nil) != tc.fail {
				t.Fatalf("err = %v, want failure %v", err, tc.fail)
			}
			got := ""
			if state.Answer != nil {
				got = state.Answer.ResponseText
			}
			if got != tc.want {
				t.Fatalf("answer = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConfigureANXDesk(t *testing.T) {
	for name, tc := range map[string]struct {
		url, token, secret string
		ok                 bool
	}{
		"unset":         {ok: true},
		"https":         {url: "https://desk.example/", token: "t", ok: true},
		"own secret":    {url: "https://desk.example", token: "t", secret: deskTestSecret, ok: true},
		"cleartext":     {url: "http://desk.example", token: "t"},
		"missing token": {url: "https://desk.example"},
		"missing URL":   {token: "t"},
		"short secret":  {url: "https://desk.example", token: "t", secret: "short"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := (&Handler{}).ConfigureANXDesk(tc.url, tc.token, tc.secret); (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok %v", err, tc.ok)
			}
		})
	}
}
