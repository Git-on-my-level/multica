package handler

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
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
		result := testHandler.enqueueCommentAgentTriggers(ctx, issue, commentDeliverySourceForTest(t, parseUUID(commentID)),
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

func TestAssigneeRepliesMergeAcrossThreads(t *testing.T) {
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
		result := testHandler.enqueueCommentAgentTriggers(ctx, issue, commentDeliverySourceForTest(t, parseUUID(commentID)),
			[]commentAgentTrigger{{Agent: agent, Source: commentTriggerSourceIssueAssignee, AlreadyPending: pending}})
		if result[agentID].status != want {
			t.Fatalf("enqueue %s: got %+v, want %s", commentID, result[agentID], want)
		}
	}
	enqueue(rootA, false, DispatchQueued)
	enqueue(rootB, false, DispatchCoalesced) // stale pre-check after another thread won
	enqueue(replyA, true, DispatchCoalesced)
	tasks, err := testHandler.Queries.ListTasksByIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || uuidToString(tasks[0].TriggerCommentID) != replyA || uuidToString(tasks[0].CommentThreadID) != rootA {
		t.Fatalf("want one run anchored at the latest reply, got %+v", tasks)
	}
	ids := tasks[0].CoalescedCommentIds
	if len(ids) != 2 || !slices.Contains(ids, parseUUID(rootA)) || !slices.Contains(ids, parseUUID(rootB)) {
		t.Fatalf("lost earlier triggers: %v", ids)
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
		result := testHandler.enqueueCommentAgentTriggers(ctx, issue, commentDeliverySourceForTest(t, parseUUID(commentID)),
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

func TestDeferredCommentThreadsShareOneSlot(t *testing.T) {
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
	promoted, err := testHandler.Queries.PromoteDueDeferredTasksForRuntime(ctx, db.PromoteDueDeferredTasksForRuntimeParams{RuntimeID: parseUUID(runtimeID), RuntimeStaleSecs: 150})
	if err != nil {
		t.Fatal(err)
	}
	if len(promoted) != 1 {
		t.Fatalf("promoted %d runs, want one per agent on this issue", len(promoted))
	}
	for _, id := range []string{a, b, anotherA} {
		row, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(id))
		if err != nil {
			t.Fatal(err)
		}
		if row.ID != promoted[0].ID && row.Status != "deferred" {
			t.Fatalf("other tasks must stay deferred, got %s", row.Status)
		}
	}
}

func TestConcurrentIssueTriggersQueueBehindRunningAndReuseCancelledSlot(t *testing.T) {
	ctx := context.Background()
	runtimeID := dbfx.Runtime(t, "queue runtime")
	agentID := dbfx.Agent(t, "assignee", runtimeID, testutil.Cols{"max_concurrent_tasks": 4})
	otherID := dbfx.Agent(t, "other agent", runtimeID)
	issueID := dbfx.Issue(t, "queue issue", testutil.Cols{"assignee_type": "agent", "assignee_id": agentID})
	dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID, "issue_id": issueID, "status": "running"})
	issue, err := testHandler.Queries.GetIssue(ctx, parseUUID(issueID))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := testHandler.Queries.GetAgent(ctx, parseUUID(agentID))
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{dbfx.Comment(t, issueID, "A"), dbfx.Comment(t, issueID, "B"), dbfx.Comment(t, issueID, "C")}
	t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM agent_task_queue WHERE issue_id = $1", issueID) })
	start := make(chan struct{})
	results := make(chan DispatchStatus, len(roots))
	for _, root := range roots {
		go func() {
			<-start
			status, _ := testHandler.resolveCommentTriggerEnqueue(ctx, issue, commentAgentTrigger{Agent: agent, Source: commentTriggerSourceIssueAssignee}, commentDeliverySourceForTest(t, parseUUID(root)))
			results <- status
		}()
	}
	close(start)
	counts := map[DispatchStatus]int{}
	for range roots {
		counts[<-results]++
	}
	if counts[DispatchQueued] != 1 || counts[DispatchCoalesced] != 2 {
		t.Fatalf("outcomes: %v", counts)
	}
	if task, err := testHandler.TaskService.ClaimTask(ctx, agent.ID); err != nil || task != nil {
		t.Fatalf("second claim: %v, %v", task, err)
	}
	if _, err := testHandler.TaskService.EnqueueExplicitCommentMention(ctx, issue, parseUUID(otherID), parseUUID(roots[0]), pgtype.UUID{}); err != nil {
		t.Fatal(err)
	}
	if countQueuedCommentTriggerTasks(t, issueID, otherID) != 1 {
		t.Fatal("second agent needs its own slot")
	}
	tasks, err := testHandler.Queries.ListTasksByIssue(ctx, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 {
		t.Fatalf("got %d tasks, want one running and two agents queued", len(tasks))
	}
	for _, task := range tasks {
		if task.AgentID != agent.ID || task.Status != "queued" {
			continue
		}
		for _, root := range roots {
			if task.TriggerCommentID != parseUUID(root) && !slices.Contains(task.CoalescedCommentIds, parseUUID(root)) {
				t.Fatalf("missing trigger %s", root)
			}
		}
		if _, err := testHandler.Queries.CancelAgentTask(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	next := dbfx.Comment(t, issueID, "after cancel")
	if _, err := testHandler.TaskService.EnqueueTaskForIssue(ctx, issue, parseUUID(next)); err != nil {
		t.Fatal(err)
	}
	if countQueuedCommentTriggerTasks(t, issueID, agentID) != 1 {
		t.Fatal("cancel did not free the queued slot")
	}
}
