package handler

import (
	"context"
	"testing"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestExplicitMentionsMergeAcrossThreads(t *testing.T) {
	ctx := context.Background()
	runtimeID := dbfx.Runtime(t, "thread queue runtime")
	agentID := dbfx.Agent(t, "thread queue agent", runtimeID)
	issueID := dbfx.Issue(t, "thread queue issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	rootA := dbfx.Comment(t, issueID, "thread A")
	rootB := dbfx.Comment(t, issueID, "thread B")
	t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM agent_task_queue WHERE issue_id = $1", issueID) })
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := testHandler.Queries.GetAgent(ctx, parseUUID(agentID))
	if err != nil {
		t.Fatal(err)
	}
	enqueue := func(commentID string, pending bool, want DispatchStatus) {
		t.Helper()
		result := testHandler.enqueueCommentAgentTriggers(ctx, issue, parseUUID(commentID),
			[]commentAgentTrigger{{Agent: agent, Source: commentTriggerSourceMentionAgent, AlreadyPending: pending}})
		if result[agentID].status != want {
			t.Fatalf("enqueue %s: got %+v, want %s", commentID, result[agentID], want)
		}
	}
	enqueue(rootA, false, DispatchQueued)
	// Explicit mentions coalesce even when they start in separate threads.
	enqueue(rootB, true, DispatchCoalesced)
	tasks, err := testHandler.Queries.ListTasksByIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("got %d runs, want one coalesced mention run", len(tasks))
	}
	if uuidToString(tasks[0].TriggerCommentID) != rootB || len(tasks[0].CoalescedCommentIds) != 1 || uuidToString(tasks[0].CoalescedCommentIds[0]) != rootA {
		t.Fatalf("wrong coalesced mention input: trigger=%s comments=%v", uuidToString(tasks[0].TriggerCommentID), tasks[0].CoalescedCommentIds)
	}
}

func TestAssigneeRepliesRemainThreadScoped(t *testing.T) {
	ctx := context.Background()
	runtimeID := dbfx.Runtime(t, "plain reply thread runtime")
	agentID := dbfx.Agent(t, "plain reply thread agent", runtimeID)
	issueID := dbfx.Issue(t, "plain reply thread issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	rootA := dbfx.Comment(t, issueID, "thread A")
	rootB := dbfx.Comment(t, issueID, "thread B")
	replyA := dbfx.Comment(t, issueID, "reply to thread A", testutil.Cols{"parent_id": rootA})
	t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM agent_task_queue WHERE issue_id = $1", issueID) })
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := testHandler.Queries.GetAgent(ctx, parseUUID(agentID))
	if err != nil {
		t.Fatal(err)
	}
	enqueue := func(commentID string, pending bool, want DispatchStatus) {
		t.Helper()
		result := testHandler.enqueueCommentAgentTriggers(ctx, issue, parseUUID(commentID),
			[]commentAgentTrigger{{Agent: agent, Source: commentTriggerSourceIssueAssignee, AlreadyPending: pending}})
		if result[agentID].status != want {
			t.Fatalf("enqueue %s: got %+v, want %s", commentID, result[agentID], want)
		}
	}
	enqueue(rootA, false, DispatchQueued)
	enqueue(rootB, true, DispatchQueued)
	enqueue(replyA, true, DispatchCoalesced)
	tasks, err := testHandler.Queries.ListTasksByIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("got %d runs, want one per reply thread", len(tasks))
	}
	for _, task := range tasks {
		switch uuidToString(task.CommentThreadID) {
		case rootA:
			if uuidToString(task.TriggerCommentID) != replyA {
				t.Fatalf("thread A trigger = %s, want %s", uuidToString(task.TriggerCommentID), replyA)
			}
		case rootB:
			if uuidToString(task.TriggerCommentID) != rootB {
				t.Fatalf("thread B trigger = %s, want %s", uuidToString(task.TriggerCommentID), rootB)
			}
		default:
			t.Fatalf("wrong thread scope: %s", uuidToString(task.CommentThreadID))
		}
	}
}

// Clients place a queued run under the newest comment it answers. Folding a
// reply into that run leaves its status alone, so only task:coalesced moves the
// run's block under the reply on open issue pages.
func TestCommentFoldedIntoQueuedRunBroadcastsCoalesced(t *testing.T) {
	ctx := context.Background()
	runtimeID := dbfx.Runtime(t, "coalesced broadcast runtime")
	agentID := dbfx.Agent(t, "coalesced broadcast agent", runtimeID)
	issueID := dbfx.Issue(t, "coalesced broadcast issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	root := dbfx.Comment(t, issueID, "release flow is incomplete")
	reply := dbfx.Comment(t, issueID, "so is the issue pipeline", testutil.Cols{"parent_id": root})
	t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM agent_task_queue WHERE issue_id = $1", issueID) })
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := testHandler.Queries.GetAgent(ctx, parseUUID(agentID))
	if err != nil {
		t.Fatal(err)
	}
	coalesced := make(chan events.Event, 4)
	testHandler.Bus.Subscribe(protocol.EventTaskCoalesced, func(e events.Event) {
		if payload, ok := e.Payload.(map[string]any); ok && payload["issue_id"] == issueID {
			coalesced <- e
		}
	})
	enqueue := func(commentID string, pending bool, want DispatchStatus) {
		t.Helper()
		result := testHandler.enqueueCommentAgentTriggers(ctx, issue, parseUUID(commentID),
			[]commentAgentTrigger{{Agent: agent, Source: commentTriggerSourceIssueAssignee, AlreadyPending: pending}})
		if result[agentID].status != want {
			t.Fatalf("enqueue %s: got %+v, want %s", commentID, result[agentID], want)
		}
	}

	enqueue(root, false, DispatchQueued)
	if len(coalesced) != 0 {
		t.Fatal("a new run must not be announced as coalesced")
	}
	enqueue(reply, true, DispatchCoalesced)

	tasks, err := testHandler.Queries.ListTasksByIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || uuidToString(tasks[0].TriggerCommentID) != reply {
		t.Fatalf("reply did not fold into the queued run: %+v", tasks)
	}
	if len(coalesced) != 1 {
		t.Fatalf("got %d task:coalesced events, want 1", len(coalesced))
	}
	event := <-coalesced
	payload := event.Payload.(map[string]any)
	if event.WorkspaceID != uuidToString(issue.WorkspaceID) || payload["task_id"] != uuidToString(tasks[0].ID) || payload["status"] != "queued" {
		t.Fatalf("wrong task:coalesced event: workspace=%s payload=%+v", event.WorkspaceID, payload)
	}
}

func TestDeferredCommentThreadsPromoteIndependently(t *testing.T) {
	ctx := context.Background()
	runtimeID := dbfx.Runtime(t, "thread promotion runtime")
	agentID := dbfx.Agent(t, "thread promotion agent", runtimeID)
	issueID := dbfx.Issue(t, "thread promotion issue")
	rootA := dbfx.Comment(t, issueID, "A")
	rootB := dbfx.Comment(t, issueID, "B")
	create := func(root string) string {
		return dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "trigger_comment_id": root, "status": "deferred", "fire_at": testutil.Raw("now()-interval '1 minute'")})
	}
	a, b := create(rootA), create(rootB)
	anotherA := create(rootA)
	promoted, err := testHandler.Queries.PromoteDueDeferredTasksForRuntime(ctx, db.PromoteDueDeferredTasksForRuntimeParams{
		RuntimeID:        parseUUID(runtimeID),
		RuntimeStaleSecs: service.RuntimeClaimFreshnessSeconds,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(promoted) != 2 {
		t.Fatalf("promoted %d runs, want one per thread", len(promoted))
	}
	for _, id := range []string{a, b} {
		row, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(id))
		if err != nil || row.Status != "queued" {
			t.Fatalf("thread did not promote: %s / %v", row.Status, err)
		}
	}
	row, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(anotherA))
	if err != nil || row.Status != "deferred" {
		t.Fatalf("second run in A must stay deferred: %s / %v", row.Status, err)
	}
}
