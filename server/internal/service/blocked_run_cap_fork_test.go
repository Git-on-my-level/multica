package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const testRunCap = 3

// cappedFixture is a blocked issue whose last testRunCap runs changed nothing.
func cappedFixture(t *testing.T) (principalFixture, *IssueWakeupService, pgtype.UUID, string) {
	t.Helper()
	f, s, issue, agent := wakeFixture(t)
	s.Tasks.BlockedRunCap = testRunCap
	f.Exec(t, "UPDATE issue SET assignee_type='agent',assignee_id=$2 WHERE id=$1", issue, agent)
	wakeSetStatus(t, f, issue, "blocked")
	fruitlessRuns(t, f, issue, agent, testRunCap)
	wantCapped(t, s, issue, true)
	return f, s, issue, agent
}

func fruitlessRuns(t *testing.T, f principalFixture, issue pgtype.UUID, agent string, n int) {
	t.Helper()
	for range n {
		f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "completed",
			"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')"),
			"started_at": testutil.Raw("clock_timestamp()"), "completed_at": testutil.Raw("clock_timestamp()")})
	}
}

func wantCapped(t *testing.T, s *IssueWakeupService, issue pgtype.UUID, want bool) {
	t.Helper()
	err := s.Tasks.guardBlockedRunCap(context.Background(), s.Tasks.Queries, issue, false)
	if got := errors.Is(err, ErrBlockedRunCap); got != want || (err != nil && !got) {
		t.Fatalf("capped = %v (%v), want %v", got, err, want)
	}
}

func cappedIssue(t *testing.T, f principalFixture, id pgtype.UUID) db.Issue {
	t.Helper()
	issue, err := f.q.GetIssue(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return issue
}

func TestBlockedRunCapCountsOnlyFruitlessBlockedRuns(t *testing.T) {
	f, s, issue, agent := wakeFixture(t)
	s.Tasks.BlockedRunCap = testRunCap

	// Runs on an issue that is not blocked are never capped, and runs from
	// before it was blocked do not count afterwards.
	fruitlessRuns(t, f, issue, agent, testRunCap+2)
	wantCapped(t, s, issue, false)
	wakeSetStatus(t, f, issue, "blocked")
	wantCapped(t, s, issue, false)

	fruitlessRuns(t, f, issue, agent, testRunCap-1)
	runtime := testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")
	f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": runtime, "status": "cancelled", "started_at": testutil.Raw("clock_timestamp()")})
	f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": runtime, "status": "failed"}) // never started
	f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": runtime})                     // still queued
	wantCapped(t, s, issue, false)

	// A failed run costs as much as a completed one.
	f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": runtime, "status": "failed", "started_at": testutil.Raw("clock_timestamp()")})
	wantCapped(t, s, issue, true)

	err := s.Tasks.guardBlockedRunCap(context.Background(), f.q, issue, false)
	var capErr *BlockedRunCapError
	if !errors.As(err, &capErr) || capErr.Cap != testRunCap || !strings.HasPrefix(err.Error(), "no_progress_run_cap: ") {
		t.Fatalf("refusal is not structured: %v", err)
	}
	if got := dispatchFailReasonCode(err); got != dispatch.ReasonNoProgressRunCap {
		t.Fatalf("reason code = %s", got)
	}

	s.Tasks.BlockedRunCap = 0
	wantCapped(t, s, issue, false)
}

func TestBlockedRunCapResetsOnProgress(t *testing.T) {
	ctx := context.Background()
	githubPR := func(t *testing.T, f principalFixture, issue pgtype.UUID) string {
		pr := f.Insert(t, "github_pull_request", testutil.Cols{
			"workspace_id": f.WorkspaceID, "installation_id": 1, "repo_owner": "o", "repo_name": "r",
			"pr_number": 1, "title": "t", "state": "open", "html_url": "https://example.test/1", "head_sha": "a",
			"pr_created_at": testutil.Raw("now()"), "pr_updated_at": testutil.Raw("now()")})
		f.Cleanup(t, "DELETE FROM issue_pull_request WHERE pull_request_id=$1", pr)
		f.Exec(t, "INSERT INTO issue_pull_request (issue_id,pull_request_id) VALUES ($1,$2)", issue, pr)
		return pr
	}
	vcsPR := func(t *testing.T, f principalFixture, issue pgtype.UUID) string {
		pr := f.Insert(t, "vcs_pull_request", testutil.Cols{
			"workspace_id": f.WorkspaceID, "connection_id": testutil.Raw("gen_random_uuid()"), "repo_owner": "o", "repo_name": "r",
			"pr_number": 1, "title": "t", "state": "open", "html_url": "https://example.test/1", "head_sha": "a",
			"pr_created_at": testutil.Raw("now()"), "pr_updated_at": testutil.Raw("now()")})
		f.Cleanup(t, "DELETE FROM issue_vcs_pull_request WHERE pull_request_id=$1", pr)
		f.Exec(t, "INSERT INTO issue_vcs_pull_request (issue_id,pull_request_id) VALUES ($1,$2)", issue, pr)
		return pr
	}
	block := func(t *testing.T, f principalFixture, issue pgtype.UUID) pgtype.UUID {
		blocker := f.Issue(t, "blocker")
		f.Cleanup(t, "DELETE FROM issue_blocker WHERE issue_id=$1", issue)
		f.Exec(t, `INSERT INTO issue_blocker (workspace_id,issue_id,blocker_issue_id,created_by_type,created_by_id)
			VALUES ($1,$2,$3,'member',$4)`, f.WorkspaceID, issue, blocker, f.UserID)
		return parseTestUUID(t, blocker)
	}
	for _, tc := range []struct {
		name string
		// prepare runs before the issue is capped again; act is the event.
		prepare func(t *testing.T, f principalFixture, issue pgtype.UUID) any
		act     func(t *testing.T, f principalFixture, s *IssueWakeupService, issue pgtype.UUID, agent string, prepared any)
		reset   bool
	}{
		{name: "status left blocked and came back", reset: true,
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, issue pgtype.UUID, _ string, _ any) {
				wakeSetStatus(t, f, issue, "in_progress")
				wakeSetStatus(t, f, issue, "blocked")
			}},
		{name: "blocked written again", reset: false,
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, issue pgtype.UUID, _ string, _ any) {
				wakeSetStatus(t, f, issue, "blocked")
			}},
		{name: "member comment", reset: true,
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, issue pgtype.UUID, _ string, _ any) {
				f.Comment(t, util.UUIDToString(issue), "try the other approach", testutil.Cols{"created_at": testutil.Raw("clock_timestamp()")})
			}},
		{name: "agent comment", reset: false,
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, issue pgtype.UUID, agent string, _ any) {
				f.Comment(t, util.UUIDToString(issue), "still blocked", testutil.Cols{"author_type": "agent", "author_id": agent, "created_at": testutil.Raw("clock_timestamp()")})
			}},
		{name: "member rerun", reset: true,
			act: func(t *testing.T, f principalFixture, s *IssueWakeupService, issue pgtype.UUID, _ string, _ any) {
				task, err := s.Tasks.RerunIssue(ctx, issue, pgtype.UUID{}, pgtype.UUID{}, parseTestUUID(t, f.UserID), false, nil)
				if err != nil || task == nil {
					t.Fatalf("a member's rerun was refused: %v", err)
				}
			}},
		{name: "blocker added", reset: true,
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, issue pgtype.UUID, _ string, _ any) {
				block(t, f, issue)
			}},
		{name: "blocker ended", reset: true,
			prepare: func(t *testing.T, f principalFixture, issue pgtype.UUID) any { return block(t, f, issue) },
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, _ pgtype.UUID, _ string, p any) {
				wakeSetStatus(t, f, p.(pgtype.UUID), "done")
			}},
		{name: "blocker moved but still open", reset: false,
			prepare: func(t *testing.T, f principalFixture, issue pgtype.UUID) any { return block(t, f, issue) },
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, _ pgtype.UUID, _ string, p any) {
				wakeSetStatus(t, f, p.(pgtype.UUID), "in_progress")
			}},
		{name: "pull request linked", reset: true,
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, issue pgtype.UUID, _ string, _ any) {
				githubPR(t, f, issue)
			}},
		{name: "github pull request pushed", reset: true,
			prepare: func(t *testing.T, f principalFixture, issue pgtype.UUID) any { return githubPR(t, f, issue) },
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, _ pgtype.UUID, _ string, p any) {
				f.Exec(t, "UPDATE github_pull_request SET head_sha='b' WHERE id=$1", p)
			}},
		{name: "github pull request refreshed at the same head", reset: false,
			prepare: func(t *testing.T, f principalFixture, issue pgtype.UUID) any { return githubPR(t, f, issue) },
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, _ pgtype.UUID, _ string, p any) {
				f.Exec(t, "UPDATE github_pull_request SET head_sha='a',title='new',updated_at=now() WHERE id=$1", p)
			}},
		{name: "vcs pull request pushed", reset: true,
			prepare: func(t *testing.T, f principalFixture, issue pgtype.UUID) any { return vcsPR(t, f, issue) },
			act: func(t *testing.T, f principalFixture, _ *IssueWakeupService, _ pgtype.UUID, _ string, p any) {
				f.Exec(t, "UPDATE vcs_pull_request SET head_sha='b' WHERE id=$1", p)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, issue, agent := cappedFixture(t)
			var prepared any
			if tc.prepare != nil {
				prepared = tc.prepare(t, f, issue)
				fruitlessRuns(t, f, issue, agent, testRunCap)
				wantCapped(t, s, issue, true)
			}
			tc.act(t, f, s, issue, agent, prepared)
			wantCapped(t, s, issue, !tc.reset)
			if tc.reset {
				// The count starts over, so a new streak is capped again.
				fruitlessRuns(t, f, issue, agent, testRunCap-1)
				wantCapped(t, s, issue, false)
				fruitlessRuns(t, f, issue, agent, 1)
				wantCapped(t, s, issue, true)
			}
		})
	}
}

// A capped issue's wakeup keeps its inputs, says why it waits, and starts its
// run once a member comments.
func TestBlockedRunCapDefersWakeupUntilHumanComment(t *testing.T) {
	ctx := context.Background()
	f, s, issue, agent := cappedFixture(t)
	w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "event", EventTypes: []string{"comment.created"}, Instruction: "Look again"})
	peer := f.Agent(t, "peer", "", testutil.Cols{"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")})
	f.Comment(t, util.UUIDToString(issue), "still blocked", testutil.Cols{"author_type": "agent", "author_id": peer, "created_at": testutil.Raw("clock_timestamp()")})
	if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1", w.ID); n != 1 {
		t.Fatalf("receipts = %d, want 1", n)
	}
	get := func() db.IssueWakeup {
		t.Helper()
		got, err := f.q.GetIssueWakeup(ctx, db.GetIssueWakeupParams{ID: w.ID, WorkspaceID: w.WorkspaceID})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for range 2 {
		wakeDispatch(t, s, w)
		got := get()
		if n := wakeRuns(t, f, w.ID); n != 0 {
			t.Fatalf("the capped issue was woken %d times", n)
		}
		if !got.Enabled || !got.NextFireAt.Valid || !strings.HasPrefix(got.LastError.String, "no_progress_run_cap: ") {
			t.Fatalf("deferred rule: %+v", got)
		}
	}

	f.Comment(t, util.UUIDToString(issue), "please look", testutil.Cols{"created_at": testutil.Raw("clock_timestamp()")})
	f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now() WHERE id=$1", w.ID)
	wakeDispatch(t, s, w)
	got := get()
	if wakeRuns(t, f, w.ID) != 1 || got.LastError.Valid {
		t.Fatalf("after a member's comment: runs=%d rule=%+v", wakeRuns(t, f, w.ID), got)
	}
	// The prompt folds inputs of one type into the latest and counts them.
	if task := taskByID(t, f, got.LastTaskID); !strings.Contains(task.HandoffNote.String, `"coalesced_count":2`) {
		t.Fatalf("the run lost the input that arrived while capped: %q", task.HandoffNote.String)
	}
}

// A deadline that passes while the issue is capped is owed, not lost: the rule
// holds its timeout input, claims no wake, and starts one run after progress.
func TestBlockedRunCapHoldsDeadlineWakeUntilProgress(t *testing.T) {
	for name, progress := range map[string]func(*testing.T, principalFixture, pgtype.UUID){
		"unblocked": func(t *testing.T, f principalFixture, issue pgtype.UUID) { wakeSetStatus(t, f, issue, "in_progress") },
		"member comment": func(t *testing.T, f principalFixture, issue pgtype.UUID) {
			f.Comment(t, util.UUIDToString(issue), "please look", testutil.Cols{"created_at": testutil.Raw("clock_timestamp()")})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, s, issue, agent := cappedFixture(t)
			w := wakeCreate(t, f, s, issue, WakeupInput{
				AgentID: agent, Kind: "event", Instruction: "Escalate if nothing changed",
				Condition:        condition(t, map[string]any{"type": "issue_field", "field": "status", "value": "in_review"}),
				ExpiresInSeconds: 3600, OnTimeout: "wake",
			})
			f.Exec(t, "UPDATE issue_wakeup SET expires_at=now()-interval '1 second' WHERE id=$1", w.ID)
			timedOut := func() int {
				return f.Count(t, "SELECT count(*) FROM activity_log WHERE issue_id=$1 AND action=$2", issue, wakeupActivityTimedOut)
			}
			for range 2 {
				drainTick(t, s, w.WorkspaceID)
				held, err := f.q.LocklessWakeup(t.Context(), w.ID)
				if err != nil {
					t.Fatal(err)
				}
				if wakeRuns(t, f, w.ID) != 0 || timedOut() != 0 {
					t.Fatalf("capped: runs=%d timed-out entries=%d, want none", wakeRuns(t, f, w.ID), timedOut())
				}
				if !held.Enabled || held.TimedOutAt.Valid || !strings.HasPrefix(held.LastError.String, "no_progress_run_cap: ") {
					t.Fatalf("the capped rule does not wait visibly: %+v", held)
				}
				if n := f.Count(t, "SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND event_type=$2 AND processed_at IS NULL", w.ID, wakeupTimeoutEventType); n != 1 {
					t.Fatalf("held timeout inputs = %d, want 1", n)
				}
			}

			progress(t, f, issue)
			drainTick(t, s, w.WorkspaceID)
			drainTick(t, s, w.WorkspaceID)
			if n := wakeRuns(t, f, w.ID); n != 1 {
				t.Fatalf("deadline runs after progress = %d, want 1", n)
			}
			got, err := f.q.LocklessWakeup(t.Context(), w.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Enabled || !got.TimedOutAt.Valid || got.LastError.Valid || timedOut() != 1 {
				t.Fatalf("rule did not end at its deadline: timed-out entries=%d rule=%+v", timedOut(), got)
			}
			if task := taskByID(t, f, got.LastTaskID); !strings.Contains(task.HandoffNote.String, wakeupTimeoutEventType) {
				t.Fatalf("the run does not say the deadline passed: %q", task.HandoffNote.String)
			}
		})
	}
}

func TestBlockedRunCapDefersTimerUntilStatusChange(t *testing.T) {
	f, s, issue, agent := cappedFixture(t)
	w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "every", IntervalSeconds: 3600, Instruction: "poll"})
	fire := func() {
		t.Helper()
		f.Exec(t, "UPDATE issue_wakeup SET next_fire_at=now()-interval '1 second' WHERE id=$1", w.ID)
		wakeDispatch(t, s, w)
	}
	fire()
	if n := wakeRuns(t, f, w.ID); n != 0 {
		t.Fatalf("capped timer started %d runs", n)
	}
	wakeSetStatus(t, f, issue, "in_progress")
	fire()
	if n := wakeRuns(t, f, w.ID); n != 1 {
		t.Fatalf("timer runs after the status change = %d, want 1", n)
	}
}

func TestBlockedRunCapLetsPeopleThrough(t *testing.T) {
	ctx := context.Background()

	t.Run("wake now", func(t *testing.T) {
		f, s, issue, agent := cappedFixture(t)
		w := wakeCreate(t, f, s, issue, WakeupInput{AgentID: agent, Kind: "every", IntervalSeconds: 3600, Instruction: "poll"})
		if err := s.Trigger(ctx, issue, w.ID, parseTestUUID(t, f.UserID)); err != nil {
			t.Fatal(err)
		}
		if n := wakeRuns(t, f, w.ID); n != 1 {
			t.Fatalf("wake now started %d runs, want 1", n)
		}
	})

	t.Run("member mention", func(t *testing.T) {
		f, s, issue, agent := cappedFixture(t)
		comment := f.Comment(t, util.UUIDToString(issue), "please look", testutil.Cols{"created_at": testutil.Raw("clock_timestamp()")})
		if _, err := s.Tasks.EnqueueTaskForMention(ctx, cappedIssue(t, f, issue), parseTestUUID(t, agent), parseTestUUID(t, comment), OriginDerived); err != nil {
			t.Fatalf("a member's mention was refused: %v", err)
		}
	})
}

func TestBlockedRunCapRefusesAutomaticRuns(t *testing.T) {
	ctx := context.Background()

	t.Run("agent mention", func(t *testing.T) {
		f, s, issue, agent := cappedFixture(t)
		comment := f.Comment(t, util.UUIDToString(issue), "over to you", testutil.Cols{"author_type": "agent", "author_id": agent, "created_at": testutil.Raw("clock_timestamp()")})
		if _, err := s.Tasks.EnqueueTaskForMention(ctx, cappedIssue(t, f, issue), parseTestUUID(t, agent), parseTestUUID(t, comment), OriginDerived); !errors.Is(err, ErrBlockedRunCap) {
			t.Fatalf("err = %v, want the cap", err)
		}
	})

	t.Run("agent rerun keeps the queued run", func(t *testing.T) {
		f, s, issue, agent := cappedFixture(t)
		pending := f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")})
		if _, err := s.Tasks.RerunIssue(ctx, issue, pgtype.UUID{}, pgtype.UUID{}, pgtype.UUID{}, false, nil); !errors.Is(err, ErrBlockedRunCap) {
			t.Fatalf("err = %v, want the cap", err)
		}
		if got := taskByID(t, f, parseTestUUID(t, pending)).Status; got != "queued" {
			t.Fatalf("the refused rerun left the queued run %s", got)
		}
	})

	t.Run("automatic retries", func(t *testing.T) {
		f, s, issue, agent := cappedFixture(t)
		if child, err := s.Tasks.MaybeRetryFailedTask(ctx, expiredTask(t, f, issue, agent, nil)); err != nil || child != nil {
			t.Fatalf("expiry retry: child=%v err=%v", child, err)
		}
		running := f.Task(t, agent, testutil.Cols{"issue_id": issue, "status": "running", "started_at": testutil.Raw("clock_timestamp()"),
			"runtime_id": testutil.Raw("(SELECT runtime_id FROM agent WHERE id='" + agent + "')")})
		if _, err := s.Tasks.FailTask(ctx, parseTestUUID(t, running), "timed out", "", "", "", "timeout", false, "", ""); err != nil {
			t.Fatal(err)
		}
		if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND auto_retry_reason IS NOT NULL", issue); n != 0 {
			t.Fatalf("a capped issue got %d automatic retries", n)
		}
	})
}

// The run that answers a released wait is never capped, and restarts the count.
func TestBlockedRunCapExemptsBlockersDone(t *testing.T) {
	f, s, issue, agent := cappedFixture(t)
	f.Cleanup(t, "DELETE FROM issue_blocker WHERE issue_id=$1", issue)
	blocker := f.Issue(t, "blocker")
	f.Exec(t, `INSERT INTO issue_blocker (workspace_id,issue_id,blocker_issue_id,created_by_type,created_by_id)
		VALUES ($1,$2,$3,'member',$4)`, f.WorkspaceID, issue, blocker, f.UserID)
	fruitlessRuns(t, f, issue, agent, testRunCap)
	wantCapped(t, s, issue, true)
	wakeSetStatus(t, f, parseTestUUID(t, blocker), "done")
	if err := s.TickWorkspaces(context.Background(), parseTestUUID(t, f.WorkspaceID)); err != nil {
		t.Fatal(err)
	}
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND context->>'wakeup_system'='blockers_done'", issue); n != 1 {
		t.Fatalf("blockers-done runs = %d, want 1", n)
	}
	wantCapped(t, s, issue, false)
}
