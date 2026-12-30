package service

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/dispatch"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestNormalizeRuntimeSelector(t *testing.T) {
	sel, err := NormalizeRuntimeSelector(RuntimeSelector{
		Provider:      "  Codex ",
		Requires:      []string{"Xcode", " macos ", "xcode", ""},
		PriorityOrder: []string{"Worker_VM", "idle_mac", "worker_vm"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sel.Provider != "codex" {
		t.Fatalf("provider = %q, want codex", sel.Provider)
	}
	if want := []string{"macos", "xcode"}; !reflect.DeepEqual(sel.Requires, want) {
		t.Fatalf("requires = %v, want %v", sel.Requires, want)
	}
	if want := []string{"worker_vm", "idle_mac"}; !reflect.DeepEqual(sel.PriorityOrder, want) {
		t.Fatalf("priority_order = %v, want %v", sel.PriorityOrder, want)
	}

	if _, err := NormalizeRuntimeSelector(RuntimeSelector{Provider: "   "}); err == nil {
		t.Fatal("expected error for empty provider")
	}
}

func TestRuntimeMatchesSelectorAndAgentPermitsClaimRuntime(t *testing.T) {
	wsA := util.MustParseUUID("11111111-1111-1111-1111-111111111111")
	wsB := util.MustParseUUID("22222222-2222-2222-2222-222222222222")
	rt1 := util.MustParseUUID("33333333-3333-3333-3333-333333333333")
	rt2 := util.MustParseUUID("44444444-4444-4444-4444-444444444444")

	selJSON, _ := json.Marshal(RuntimeSelector{
		Provider: "codex",
		Requires: []string{"macos", "xcode"},
	})

	matchingRuntime := db.AgentRuntime{
		ID:           rt1,
		WorkspaceID:  wsA,
		Provider:     "codex",
		Capabilities: []byte(`["macos","arm64","codex","xcode","prod-ro"]`),
		Headroom:     []byte(`{"cpu_pct":30,"ram_pct":45,"admitting":true}`),
	}

	if !RuntimeMatchesSelector(matchingRuntime, selJSON) {
		t.Fatal("expected matchingRuntime to satisfy selector")
	}

	// Legacy empty headroom `{}` defaults to admitting=true.
	legacyHeadroom := matchingRuntime
	legacyHeadroom.Headroom = []byte(`{}`)
	if !RuntimeMatchesSelector(legacyHeadroom, selJSON) {
		t.Fatal("expected empty headroom to default to admitting=true")
	}

	// Saturated headroom admitting=false must be rejected.
	saturated := matchingRuntime
	saturated.Headroom = []byte(`{"cpu_pct":95,"ram_pct":50,"admitting":false}`)
	if RuntimeMatchesSelector(saturated, selJSON) {
		t.Fatal("expected saturated runtime to be rejected")
	}

	// Missing required capability must be rejected.
	missingCap := matchingRuntime
	missingCap.Capabilities = []byte(`["macos","arm64","codex"]`)
	if RuntimeMatchesSelector(missingCap, selJSON) {
		t.Fatal("expected runtime missing xcode capability to be rejected")
	}

	// Wrong provider must be rejected.
	wrongProvider := matchingRuntime
	wrongProvider.Provider = "claude"
	if RuntimeMatchesSelector(wrongProvider, selJSON) {
		t.Fatal("expected wrong provider to be rejected")
	}

	// Pooled agent permits matching runtime in same workspace, rejects other workspace.
	pooledAgent := db.Agent{
		WorkspaceID:     wsA,
		RuntimeSelector: selJSON,
	}
	if !AgentHasRuntime(pooledAgent) {
		t.Fatal("expected pooled agent to report AgentHasRuntime=true")
	}
	if !AgentPermitsClaimRuntime(pooledAgent, matchingRuntime) {
		t.Fatal("expected pooled agent to permit matching runtime in same workspace")
	}
	otherWSRuntime := matchingRuntime
	otherWSRuntime.WorkspaceID = wsB
	if AgentPermitsClaimRuntime(pooledAgent, otherWSRuntime) {
		t.Fatal("expected pooled agent to reject runtime in different workspace")
	}

	// Pinned agent permits only its exact RuntimeID.
	pinnedAgent := db.Agent{
		WorkspaceID: wsA,
		RuntimeID:   rt1,
	}
	if !AgentPermitsClaimRuntime(pinnedAgent, matchingRuntime) {
		t.Fatal("expected pinned agent to permit its own runtime")
	}
	otherRuntime := matchingRuntime
	otherRuntime.ID = rt2
	if AgentPermitsClaimRuntime(pinnedAgent, otherRuntime) {
		t.Fatal("expected pinned agent to reject a different runtime")
	}

	// Unbound agent has neither runtime_id nor runtime_selector.
	unbound := db.Agent{WorkspaceID: wsA}
	if AgentHasRuntime(unbound) {
		t.Fatal("expected unbound agent to report AgentHasRuntime=false")
	}
	if AgentPermitsClaimRuntime(unbound, matchingRuntime) {
		t.Fatal("expected unbound agent to reject claim")
	}
}

func TestAgentReadinessPooledVsUnbound(t *testing.T) {
	ctx := context.Background()

	// Unbound agent remains blocked with ReasonAgentRuntimeRequired.
	verdict, err := AgentReadiness(ctx, RuntimeLookup{}, db.Agent{})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !verdict.Blocked() || verdict.Reason != dispatch.ReasonAgentRuntimeRequired {
		t.Fatalf("unbound verdict = %+v, want blocked ReasonAgentRuntimeRequired", verdict)
	}

	// Pooled agent with valid runtime_selector is not rejected as unbound.
	pooled := db.Agent{
		RuntimeID:       pgtype.UUID{},
		RuntimeSelector: []byte(`{"provider":"codex","requires":["linux"]}`),
	}
	verdict, err = AgentReadiness(ctx, RuntimeLookup{}, pooled)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if verdict.Blocked() {
		t.Fatalf("pooled agent should not be blocked, got %+v", verdict)
	}
}

func TestPooledAgentClaimSelectionViaListClaimCandidates(t *testing.T) {
	ctx := context.Background()
	pool := sharedTestPool(t)
	q := db.New(pool)
	bootstrap := testutil.New(pool, "", "")
	user := bootstrap.User(t, "Pool Owner", "pool-owner-"+uuid.NewString()+"@example.com")
	otherUser := bootstrap.User(t, "Other Owner", "pool-other-"+uuid.NewString()+"@example.com")
	workspace := bootstrap.Workspace(t, "Pool WS", "pool-ws-"+uuid.NewString())
	fx := testutil.New(pool, workspace, user)
	fx.Member(t, workspace, user, "owner")
	fx.Member(t, workspace, otherUser, "member")

	// Matching public runtime with preferred capability tag.
	preferredRT := fx.Runtime(t, "preferred-rt", testutil.Cols{
		"provider":     "codex",
		"status":       "online",
		"visibility":   "public",
		"capabilities": `["linux","worker_vm","codex"]`,
		"headroom":     `{"cpu_pct":20,"ram_pct":30,"admitting":true}`,
	})
	// Matching public runtime with lower-priority capability tag.
	fallbackRT := fx.Runtime(t, "fallback-rt", testutil.Cols{
		"provider":     "codex",
		"status":       "online",
		"visibility":   "public",
		"capabilities": `["linux","idle_mac","codex"]`,
		"headroom":     `{"cpu_pct":10,"ram_pct":20,"admitting":true}`,
	})
	// Saturated runtime (admitting=false) must be skipped.
	saturatedRT := fx.Runtime(t, "saturated-rt", testutil.Cols{
		"provider":     "codex",
		"status":       "online",
		"visibility":   "public",
		"capabilities": `["linux","worker_vm","codex"]`,
		"headroom":     `{"cpu_pct":98,"ram_pct":95,"admitting":false}`,
	})
	// Wrong-capability runtime must be skipped.
	missingCapRT := fx.Runtime(t, "missing-cap-rt", testutil.Cols{
		"provider":     "codex",
		"status":       "online",
		"visibility":   "public",
		"capabilities": `["macos","codex"]`,
		"headroom":     `{"admitting":true}`,
	})
	// Private runtime owned by another user must be skipped.
	foreignPrivateRT := fx.Runtime(t, "foreign-private-rt", testutil.Cols{
		"provider":     "codex",
		"status":       "online",
		"visibility":   "private",
		"owner_id":     otherUser,
		"capabilities": `["linux","worker_vm","codex"]`,
		"headroom":     `{"admitting":true}`,
	})

	pooledAgentID := fx.Insert(t, "agent", testutil.Cols{
		"workspace_id":     workspace,
		"name":             "pooled-codex",
		"runtime_mode":     "local",
		"runtime_id":       nil,
		"runtime_selector": `{"provider":"codex","requires":["linux"],"priority_order":["worker_vm","idle_mac"]}`,
		"owner_id":         user,
		"visibility":       "workspace",
	})
	issueID := fx.Issue(t, "pooled claim issue")
	taskID := fx.Task(t, pooledAgentID, testutil.Cols{
		"runtime_id": nil,
		"issue_id":   issueID,
		"status":     "queued",
	})

	svc := NewTaskService(q, pool, nil, events.New())

	// Non-matching runtimes must see zero candidates and claim nothing.
	for _, rt := range []string{saturatedRT, missingCapRT, foreignPrivateRT} {
		claimed, err := svc.ClaimTaskForRuntime(ctx, util.MustParseUUID(rt))
		if err != nil {
			t.Fatalf("ClaimTaskForRuntime(%s): %v", rt, err)
		}
		if claimed != nil {
			t.Fatalf("expected nil claim for ineligible runtime %s, got task %s", rt, util.UUIDToString(claimed.ID))
		}
	}

	// Batch claim across fallbackRT + preferredRT must pick preferredRT via priority_order.
	batch, _, err := svc.ClaimTasksForRuntimesWithAdmissionAndRecovery(ctx, []pgtype.UUID{
		util.MustParseUUID(fallbackRT),
		util.MustParseUUID(preferredRT),
	}, 1, nil, nil)
	if err != nil {
		t.Fatalf("ClaimTasksForRuntimesWithAdmissionAndRecovery: %v", err)
	}
	if len(batch) != 1 || util.UUIDToString(batch[0].ID) != taskID {
		t.Fatalf("batch claimed = %+v, want task %s", batch, taskID)
	}
	if util.UUIDToString(batch[0].RuntimeID) != preferredRT {
		t.Fatalf("claimed runtime_id = %s, want preferred %s", util.UUIDToString(batch[0].RuntimeID), preferredRT)
	}

	// Second pooled task claimed via singular ClaimTaskForRuntime on fallbackRT.
	issue2 := fx.Issue(t, "pooled claim issue 2")
	task2ID := fx.Task(t, pooledAgentID, testutil.Cols{
		"runtime_id": nil,
		"issue_id":   issue2,
		"status":     "queued",
	})
	claimed, err := svc.ClaimTaskForRuntime(ctx, util.MustParseUUID(fallbackRT))
	if err != nil {
		t.Fatalf("ClaimTaskForRuntime(fallbackRT): %v", err)
	}
	if claimed == nil || util.UUIDToString(claimed.ID) != task2ID || util.UUIDToString(claimed.RuntimeID) != fallbackRT {
		t.Fatalf("singular claim = %+v, want task %s on %s", claimed, task2ID, fallbackRT)
	}
}
