package service

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestANXAskIDForms(t *testing.T) {
	for id, want := range map[string]struct{ wait, v1 bool }{
		"event:ev_waiting":                     {true, true},
		"0b9f8a52-1111-4c4c-9a9a-000000000001": {true, false},
		"th_abc123":                            {true, false},
		"":                                     {},
		"event:":                               {},
		"thread:th_abc":                        {},
		"../asks":                              {},
		strings.Repeat("a", 129):               {},
	} {
		if ValidANXAskID(id) != want.wait || ValidANXEventAskID(id) != want.v1 {
			t.Errorf("%q: wait=%v v1=%v, want %+v", id, ValidANXAskID(id), ValidANXEventAskID(id), want)
		}
	}
}

func TestClipDeskTextCountsEscapedBytes(t *testing.T) {
	for _, tc := range []struct {
		value, want string
		clipped     bool
	}{
		{"short", "short", false},
		{"123456789012", "123456789012", false},
		{"1234567890123", "123456789012", true},
		{"<<<", "<<", true},
		{"\"\"\"\"\"\"\"", "\"\"\"\"\"\"", true},
		{"ééééééé", "éééééé", true},
	} {
		if got, clipped := clipDeskText(tc.value, 12); got != tc.want || clipped != tc.clipped {
			t.Errorf("%q: got %q clipped=%v", tc.value, got, clipped)
		}
	}
}

func TestClipDeskAnswerBoundsTheSerializedWhole(t *testing.T) {
	base := DeskAnswer{OptionID: "opt_b", Human: "user_123", Assurance: 3, ProposalRevision: 2, CreatedAt: time.Now()}
	long := func(unit string) string { return strings.Repeat(unit, 20000) }
	for name, tc := range map[string]struct {
		response, comment        string
		wholeResponse, keepsNote bool
	}{
		"escaped response and comment": {long("<"), long("&"), false, true},
		"multibyte":                    {long("é"), long("界"), false, true},
		"short response, long comment": {"Ship it", long("<"), true, true},
		"long response, short comment": {long("x"), "Only after 5pm", false, true},
		"long response, no comment":    {long("\n"), "", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			in := base
			in.ResponseText, in.Comment = tc.response, tc.comment
			got := clipDeskAnswer(in)
			if size := deskJSONSize(got); size > maxDeskFactBytes || size < maxDeskFactBytes-20 {
				t.Fatalf("serialized answer is %d bytes, want just under %d", size, maxDeskFactBytes)
			}
			if !got.Truncated || got.OptionID != "opt_b" || got.Human != "user_123" || got.Assurance != 3 {
				t.Fatalf("the decision's metadata changed: %+v", got)
			}
			if got.ResponseText == "" || !strings.HasPrefix(tc.response, got.ResponseText) || !strings.HasPrefix(tc.comment, got.Comment) ||
				!utf8.ValidString(got.ResponseText+got.Comment) || (got.Comment != "") != tc.keepsNote {
				t.Fatal("the text is not a usable prefix")
			}
			if tc.wholeResponse && got.ResponseText != tc.response || len(tc.comment) < 100 && got.Comment != tc.comment {
				t.Fatal("a short text was clipped for a long one")
			}
		})
	}
	short := base
	short.ResponseText, short.Comment = "yes", "note"
	if clipDeskAnswer(short) != short {
		t.Fatal("a short answer changed")
	}
}

type deskWaitFixture struct {
	principalFixture
	t     *testing.T
	s     *IssueWakeupService
	issue pgtype.UUID
	agent string
	wait  db.IssueWakeup
}

const deskTestAsk = "th_service"

func newDeskWait(t *testing.T) *deskWaitFixture {
	t.Helper()
	f, s, issue, agent := wakeFixture(t)
	f.Cleanup(t, "DELETE FROM anx_issue_outcome WHERE workspace_id=$1", f.WorkspaceID)
	ctx := context.Background()
	tx, err := f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := f.q.WithTx(tx)
	row, err := q.LockWakeupIssue(ctx, issue)
	if err != nil {
		t.Fatal(err)
	}
	row.AssigneeType, row.AssigneeID = pgtype.Text{String: "agent", Valid: true}, parseTestUUID(t, agent)
	wait, _, err := s.RegisterStatusWait(ctx, tx, q, row, parseTestUUID(t, f.UserID), pgtype.UUID{}, "anx:"+deskTestAsk)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return &deskWaitFixture{f, t, s, issue, agent, wait}
}

func (f *deskWaitFixture) apply(delivery string, state DeskThreadState) error {
	ctx := context.Background()
	tx, err := f.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := RecordDeskThreadState(ctx, tx, f.wait.WorkspaceID, deskTestAsk, delivery, state); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (f *deskWaitFixture) record(delivery string, state DeskThreadState) {
	f.t.Helper()
	if err := f.apply(delivery, state); err != nil {
		f.t.Fatal(err)
	}
}

func (f *deskWaitFixture) tick() {
	f.t.Helper()
	if err := f.s.TickWorkspaces(context.Background(), f.wait.WorkspaceID); err != nil {
		f.t.Fatal(err)
	}
}

func (f *deskWaitFixture) expect(want int, what, query string, args ...any) {
	f.t.Helper()
	if got := f.Count(f.t, query, args...); got != want {
		f.t.Fatalf("%s: got %d, want %d", what, got, want)
	}
}

func (f *deskWaitFixture) pending(want int) {
	f.t.Helper()
	f.expect(want, "pending decision receipts", `SELECT count(*) FROM issue_wakeup_receipt
		WHERE wakeup_id=$1 AND event_type='condition.met' AND processed_at IS NULL`, f.wait.ID)
}

func (f *deskWaitFixture) armed(want int) {
	f.t.Helper()
	f.expect(want, "armed waits", "SELECT count(*) FROM issue_wakeup WHERE id=$1 AND enabled AND last_task_id IS NULL", f.wait.ID)
}

// runsShowing counts the issue's wakeup runs whose prompt has the text.
func (f *deskWaitFixture) runsShowing(want int, text string) {
	f.t.Helper()
	f.expect(want, "runs showing "+text, `SELECT count(*) FROM agent_task_queue
		WHERE issue_id=$1 AND position($2 in handoff_note)>0`, f.issue, text)
}

func deskAnswered(version int64, text string) DeskThreadState {
	return DeskThreadState{Version: version, Closed: true, CloseReason: "answered", Answer: &DeskAnswer{ResponseText: text, Assurance: 3}}
}

func deskOpen(version int64) DeskThreadState { return DeskThreadState{Version: version} }

// The scheduler recorded the decision but kept it for a run waiting to start.
func TestDeskReopenDiscardsUndeliveredDecision(t *testing.T) {
	f := newDeskWait(t)
	waiting := wakeWaitingRun(t, f.principalFixture, f.issue, f.agent, f.UserID)
	f.record("d-1", deskAnswered(2, "rescinded"))
	f.tick()
	f.pending(1)
	f.armed(1)

	f.record("o-1", deskOpen(3))
	f.pending(0)
	if notes := wakeClaim(t, f.principalFixture, f.s, waiting); notes != "" {
		t.Fatalf("the claimed run got the rescinded answer: %q", notes)
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", waiting)
	f.tick()
	f.armed(1)
	f.expect(1, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)

	// The wait still settles on the next decision, even a repeated delivery.
	f.record("d-1", deskAnswered(4, "final"))
	f.tick()
	f.armed(0)
	f.runsShowing(1, "final")
	f.runsShowing(0, "rescinded")
}

// A claimed run already shows the answer, so its agent is told, and the input
// does not return to the wait when that run ends without starting.
func TestDeskReopenTellsTheRunHoldingTheDecision(t *testing.T) {
	f := newDeskWait(t)
	waiting := wakeWaitingRun(t, f.principalFixture, f.issue, f.agent, f.UserID)
	f.record("d-1", deskAnswered(2, "rescinded"))
	f.tick()
	if notes := wakeClaim(t, f.principalFixture, f.s, waiting); !strings.Contains(notes, "rescinded") {
		t.Fatalf("the claimed run lacks the decision: %q", notes)
	}
	f.record("o-1", deskOpen(3))
	f.Exec(t, "UPDATE agent_task_queue SET status='cancelled',completed_at=now() WHERE id=$1", waiting)
	f.tick()
	f.armed(1)
	f.runsShowing(0, "rescinded")
	f.runsShowing(1, "reopened Desk ask")
}

// A correction must not leave the earlier answer queued beside the new one.
func TestDeskCorrectionReplacesUndeliveredDecision(t *testing.T) {
	for _, timedOut := range []bool{false, true} {
		f := newDeskWait(t)
		waiting := wakeWaitingRun(t, f.principalFixture, f.issue, f.agent, f.UserID)
		f.record("d-1", deskAnswered(2, "superseded-text"))
		f.tick()
		if timedOut {
			// The deadline ended the rule while its input still waited.
			if err := f.q.MarkWakeupTimedOut(context.Background(), f.wait.ID); err != nil {
				t.Fatal(err)
			}
		}
		f.record("d-2", deskAnswered(3, "corrected"))
		f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", waiting)
		f.tick()
		f.runsShowing(1, "corrected")
		f.runsShowing(0, "superseded-text")
	}
}

// A dispatch that read the answer before the reopen holds the wait's lock. The
// reopen waits for it and then discards what it recorded.
func TestDeskReopenWaitsForDispatch(t *testing.T) {
	f := newDeskWait(t)
	f.record("d-1", deskAnswered(2, "rescinded"))
	ctx := context.Background()
	tx, err := f.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	q := f.q.WithTx(tx)
	w, err := q.LockIssueWakeup(ctx, f.wait.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.pollCondition(ctx, tx, q, w, time.Now()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.apply("o-1", deskOpen(3)) }()
	select {
	case err := <-done:
		t.Fatalf("the reopen did not wait for dispatch: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.pending(0)
	f.tick()
	f.armed(1)
	f.expect(0, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
}

func TestDeskOpenStateKeepsVersionWatermark(t *testing.T) {
	for name, states := range map[string][]DeskThreadState{
		"reopen after a decision":    {deskAnswered(1, "first"), deskOpen(3)},
		"reopen before any decision": {deskOpen(3)},
		"open thread seen again":     {deskOpen(1), deskOpen(3)},
		"reopen reported twice":      {deskAnswered(1, "first"), deskOpen(2), deskOpen(3)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeskWait(t)
			for i, state := range states {
				f.record("s-"+string(rune('a'+i)), state)
			}
			// Read before the reopen, committed after it.
			f.record("d-late", deskAnswered(2, "stale"))
			f.tick()
			f.armed(1)
			f.pending(0)
			f.expect(0, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
			f.expect(1, "open outcomes at version 3", `SELECT count(*) FROM anx_issue_outcome
				WHERE workspace_id=$1 AND ask_id=$2 AND outcome::jsonb->>'version'='3' AND outcome::jsonb->>'closed'='false'`,
				f.WorkspaceID, deskTestAsk)

			f.record("d-new", deskAnswered(4, "current"))
			f.tick()
			f.runsShowing(1, "current")
		})
	}
	t.Run("unchanged answer raises the version", func(t *testing.T) {
		f := newDeskWait(t)
		f.record("d-1", deskAnswered(2, "same"))
		f.record("d-2", deskAnswered(4, "same"))
		f.record("o-late", deskOpen(3))
		f.tick()
		f.tick()
		f.runsShowing(1, "same")
	})
}

// The bounded answer survives both ways a run can receive it.
func TestDeskOversizedAnswerReachesTheRun(t *testing.T) {
	big := deskAnswered(2, strings.Repeat("<", 20000))
	big.Answer.OptionID, big.Answer.Comment = "opt_kept", strings.Repeat("&", 20000)

	f := newDeskWait(t)
	f.record("d-1", big)
	f.tick()
	f.runsShowing(1, "opt_kept")
	f.runsShowing(0, strings.TrimSpace(wakeupOmittedEvidence))

	f = newDeskWait(t)
	waiting := wakeWaitingRun(t, f.principalFixture, f.issue, f.agent, f.UserID)
	f.record("d-1", big)
	f.tick()
	if notes := wakeClaim(t, f.principalFixture, f.s, waiting); !strings.Contains(notes, "opt_kept") || strings.Contains(notes, wakeupOmittedEvidence) {
		t.Fatal("the joined run lost the decision")
	}
}
