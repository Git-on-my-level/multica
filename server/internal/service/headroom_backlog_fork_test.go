package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

const spareQuota = `{"admitting":true,"quota_admitting":true,"quota_account":"codex","active_tasks":1,"max_tasks":4}`

type backlogFixture struct {
	poolFixture
	label   string
	labelID string
}

// The label is unique per test: the pull reads every workspace, and tests share
// one database.
func newBacklogFixture(t *testing.T) backlogFixture {
	t.Helper()
	f := backlogFixture{poolFixture: newPoolFixture(t), label: fmt.Sprintf("Quota-Harvest-%d", time.Now().UnixNano())}
	f.labelID = f.Insert(t, "issue_label", testutil.Cols{
		"workspace_id": f.WorkspaceID, "resource_type": "issue", "name": f.label, "color": "#000000",
	})
	return f
}

func (f backlogFixture) parked(t *testing.T, agentID string, labelled bool, over testutil.Cols) string {
	t.Helper()
	cols := testutil.Cols{"status": "backlog", "assignee_type": "agent", "assignee_id": agentID}
	for k, v := range over {
		cols[k] = v
	}
	id := f.Issue(t, "parked work", cols)
	f.Cleanup(t, `DELETE FROM activity_log WHERE issue_id = $1`, id)
	f.Cleanup(t, `DELETE FROM issue_to_label WHERE issue_id = $1`, id)
	if labelled {
		f.Exec(t, `INSERT INTO issue_to_label (issue_id, label_id) VALUES ($1, $2)`, id, f.labelID)
	}
	return id
}

func (f backlogFixture) pooledAgent(t *testing.T, name string) string {
	t.Helper()
	id := f.Agent(t, name, "", testutil.Cols{"runtime_selector": `{"provider":"codex","requires":["worker"]}`})
	f.Cleanup(t, `DELETE FROM agent_task_queue WHERE agent_id = $1`, id)
	return id
}

func (f backlogFixture) pull(t *testing.T, dryRun bool, maxPerCycle int) []string {
	t.Helper()
	picks, err := HeadroomBacklogPull{Tasks: f.svc, Label: f.label, MaxPerCycle: maxPerCycle, DryRun: dryRun}.Run(context.Background())
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	ids := make([]string, len(picks))
	for i, p := range picks {
		ids[i] = p.IssueID
	}
	return ids
}

func (f backlogFixture) state(t *testing.T, issueID string) (status string, tasks int) {
	t.Helper()
	f.QueryRow(t, `SELECT status FROM issue WHERE id = $1`, issueID).Scan(&status)
	return status, f.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id = $1`, issueID)
}

func TestHeadroomBacklogPullStartsLabelledIssue(t *testing.T) {
	f := newBacklogFixture(t)
	runtimeID := f.worker(t, "spare", spareQuota)
	unlabelled := f.parked(t, f.agentID, false, testutil.Cols{"priority": "urgent"})
	low := f.parked(t, f.agentID, true, testutil.Cols{"priority": "low"})
	high := f.parked(t, f.agentID, true, testutil.Cols{"priority": "high"})

	if got := f.pull(t, true, 1); !slices.Equal(got, []string{high}) {
		t.Fatalf("dry run picked %v, want %s", got, high)
	}
	if status, tasks := f.state(t, high); status != "backlog" || tasks != 0 {
		t.Fatalf("dry run changed the issue: %s, %d tasks", status, tasks)
	}

	if got := f.pull(t, false, 1); !slices.Equal(got, []string{high}) {
		t.Fatalf("picked %v, want %s", got, high)
	}
	if status, tasks := f.state(t, high); status != "todo" || tasks != 1 {
		t.Fatalf("started issue = %s with %d tasks, want todo with 1", status, tasks)
	}
	if n := f.Count(t, `SELECT count(*) FROM activity_log WHERE issue_id = $1 AND action = 'status_changed'`, high); n != 1 {
		t.Fatalf("status activities = %d, want 1", n)
	}
	// The agent's run has not started yet, so the next cycle adds nothing.
	if got := f.pull(t, false, 1); len(got) != 0 {
		t.Fatalf("second cycle picked %v while a run was still queued", got)
	}
	for _, id := range []string{unlabelled, low} {
		if status, tasks := f.state(t, id); status != "backlog" || tasks != 0 {
			t.Fatalf("issue %s = %s with %d tasks, want untouched", id, status, tasks)
		}
	}
	if task := f.claim(t, runtimeID, false); task == nil {
		t.Fatal("the pool did not claim the started issue")
	}
}

func TestHeadroomBacklogPullCapsLaunches(t *testing.T) {
	f := newBacklogFixture(t)
	for i := range HeadroomBacklogMaxPerCycle + 2 {
		f.parked(t, f.pooledAgent(t, fmt.Sprintf("agent-%d", i)), true, nil)
	}
	f.worker(t, "spare-0", spareQuota)
	if got := f.pull(t, true, 100); len(got) != 1 {
		t.Fatalf("one runtime justified %d launches", len(got))
	}
	for i := range HeadroomBacklogMaxPerCycle + 1 {
		f.worker(t, fmt.Sprintf("spare-%d", i+1), spareQuota)
	}
	if got := f.pull(t, true, 2); len(got) != 2 {
		t.Fatalf("launches = %d, want the configured 2", len(got))
	}
	if got := f.pull(t, true, 100); len(got) != HeadroomBacklogMaxPerCycle {
		t.Fatalf("launches = %d, want the hard cap %d", len(got), HeadroomBacklogMaxPerCycle)
	}
	if got := f.pull(t, false, 0); len(got) != 0 {
		t.Fatalf("a zero cap launched %v", got)
	}
}

func TestHeadroomBacklogPullSkips(t *testing.T) {
	for _, tc := range []struct {
		name     string
		headroom string
		setup    func(*testing.T, backlogFixture, string)
	}{
		{name: "quota exhausted", headroom: `{"admitting":false,"quota_admitting":false}`},
		{name: "quota unknown", headroom: `{"admitting":true}`},
		{name: "host saturated", headroom: `{"admitting":false,"quota_admitting":true}`},
		{name: "no free slot", headroom: `{"admitting":true,"quota_admitting":true,"active_tasks":4,"max_tasks":4}`},
		{name: "pinned agent", headroom: spareQuota, setup: func(t *testing.T, f backlogFixture, _ string) {
			f.Exec(t, `UPDATE agent SET runtime_id = (SELECT id FROM agent_runtime WHERE workspace_id = $1 LIMIT 1), runtime_selector = NULL WHERE id = $2`, f.WorkspaceID, f.agentID)
		}},
		{name: "agent at its own limit", headroom: spareQuota, setup: func(t *testing.T, f backlogFixture, _ string) {
			f.run(t, f.worker(t, "busy", `{}`), nil)
		}},
		{name: "open blocker", headroom: spareQuota, setup: func(t *testing.T, f backlogFixture, issueID string) {
			blocker := f.Issue(t, "blocker", testutil.Cols{"status": "todo"})
			f.Exec(t, `INSERT INTO issue_blocker (workspace_id, issue_id, blocker_issue_id, created_by_type, created_by_id) VALUES ($1, $2, $3, 'member', $4)`,
				f.WorkspaceID, issueID, blocker, f.UserID)
			f.Cleanup(t, `DELETE FROM issue_blocker WHERE issue_id = $1`, issueID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBacklogFixture(t)
			f.worker(t, "runtime", tc.headroom)
			issueID := f.parked(t, f.agentID, true, nil)
			if tc.setup != nil {
				tc.setup(t, f, issueID)
			}
			if got := f.pull(t, false, 1); len(got) != 0 {
				t.Fatalf("picked %v", got)
			}
			if status, tasks := f.state(t, issueID); status != "backlog" || tasks != 0 {
				t.Fatalf("issue = %s with %d tasks, want untouched", status, tasks)
			}
		})
	}
}
