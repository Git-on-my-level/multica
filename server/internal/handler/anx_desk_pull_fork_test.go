package handler

import (
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/service"
)

// newPolledDesk is a wait whose Desk webhooks all get lost.
func newPolledDesk(t *testing.T, ask string) *deskFixture {
	t.Helper()
	t.Setenv("MULTICA_ANX_DESK_WORKSPACE", "ws_test")
	t.Cleanup(func() { service.SetANXAskPuller(nil) })
	f := newDeskFixture(t, ask)
	f.detail = `{"thread_id":"` + ask + `","version":1}`
	return f
}

// check makes the wait's slow check due and runs it.
func (f *deskFixture) check() {
	f.t.Helper()
	dbfx.Exec(f.t, "UPDATE issue_wakeup SET next_fire_at=now() WHERE id=$1", f.rule)
	f.tick()
}

// eventually waits for the background read that a check starts.
func (f *deskFixture) eventually(what, query string, args ...any) {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); dbfx.Count(f.t, query, args...) != 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatalf("never saw %s", what)
		}
	}
}

func TestDeskLostWebhookIsRecoveredBySlowCheck(t *testing.T) {
	f := newPolledDesk(t, "th_lost")
	f.check()
	f.eventually("the open thread", "SELECT count(*) FROM anx_issue_outcome WHERE ask_id=$1", f.ask)
	f.armed(1)
	f.count(1, "waits scheduled for another check", `SELECT count(*) FROM issue_wakeup
		WHERE id=$1 AND expires_at IS NULL AND next_fire_at > now() + interval '5 minutes'`, f.rule)

	f.detail = answeredThread(f.ask, 3, "opt_b", "option_b", "", "2026-12-30T21:00:00Z")
	f.check()
	f.eventually("the recovered answer", "SELECT count(*) FROM issue_wakeup WHERE id=$1 AND enabled AND next_fire_at <= now()", f.rule)
	f.tick()
	f.armed(0)
	f.tasks(1, "opt_b")

	// The delivery turns up after all.
	f.send("decide", "d-late", 3, http.StatusNoContent)
	f.tick()
	f.count(1, "runs", "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", f.issue)
	f.count(1, "wakeups", "SELECT count(*) FROM issue_wakeup WHERE issue_id=$1", f.issue)
}

func TestDeskSlowCheckFailureShowsOnTheWait(t *testing.T) {
	f := newPolledDesk(t, "th_gone")
	f.status = http.StatusNotFound
	f.check()
	f.eventually("the failure on the rule", "SELECT count(*) FROM issue_wakeup WHERE id=$1 AND enabled AND last_error LIKE '%Desk returned status 404'", f.rule)
	f.armed(1)
}

// Waits armed before the slow check existed have no due time at all.
func TestRearmANXWaitsSchedulesSleepingWaits(t *testing.T) {
	f := newPolledDesk(t, "th_sleeping")
	dbfx.Exec(t, "UPDATE issue_wakeup SET next_fire_at=NULL WHERE id=$1", f.rule)
	f.detail = answeredThread(f.ask, 3, "opt_b", "option_b", "", "2026-12-30T21:00:00Z")
	f.tick()
	if f.pulls != 0 {
		t.Fatal("a sleeping wait was checked")
	}
	if err := f.svc.RearmANXWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.tick()
	f.eventually("the recovered answer", "SELECT count(*) FROM anx_issue_outcome WHERE ask_id=$1 AND status='answered'", f.ask)
}
