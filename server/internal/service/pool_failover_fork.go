package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// poolFailoverMaxAttempts bounds a failover chain: the first run plus two
// moves. The exclusion list already stops a chain from revisiting a runtime;
// this keeps a large pool on one exhausted plan from being walked end to end.
const poolFailoverMaxAttempts = 3

// poolFailoverExclusion is stored under "pool_failover" in the retry child's
// context and copied along the retry chain. The pooled branches of the claim
// queries in agent.sql read it.
type poolFailoverExclusion struct {
	RuntimeIDs []string `json:"runtime_ids"`
	Accounts   []string `json:"accounts"`
}

// poolFailoverEligible reports whether a failed task may move to another
// runtime of its agent's pool: its provider capacity ran out, and the same task
// could otherwise be retried automatically. Whether the agent is pooled, and
// whether another runtime can take the task, is decided by nextPoolFailover.
func poolFailoverEligible(failureReason string, t db.AgentTaskQueue) bool {
	switch failureReason {
	case string(taskfailure.ReasonAgentProviderQuotaLimit),
		string(taskfailure.ReasonAgentProviderCapacityOrRateLimit):
	default:
		return false
	}
	// These children were promised one specific session on one runtime.
	if required, _ := SameSessionRetry(t); required {
		return false
	}
	if required, _ := CursorRecoverySession(t); required {
		return false
	}
	return t.MaxAttempts > 1 && t.Attempt < poolFailoverMaxAttempts &&
		!t.AutopilotRunID.Valid &&
		!IsTriageTask(t) &&
		(t.IssueID.Valid || t.ChatSessionID.Valid || t.DocID.Valid || isSourceContextQuickCreateTask(t))
}

func agentIsPooled(agent db.Agent) bool {
	return !agent.RuntimeID.Valid && HasRuntimeSelector(agent.RuntimeSelector)
}

// nextPoolFailover returns the exclusion the retry child must carry, or nil
// when no other runtime in the pool can take the task and the failure should
// stand. The caller holds the agent enqueue lock, so the binding it reads
// cannot change before the insert.
func nextPoolFailover(ctx context.Context, q *db.Queries, failed db.AgentTaskQueue) ([]byte, error) {
	if !failed.RuntimeID.Valid {
		return nil, nil
	}
	var prior struct {
		Exclusion poolFailoverExclusion `json:"pool_failover"`
	}
	if len(failed.Context) > 0 {
		if err := json.Unmarshal(failed.Context, &prior); err != nil {
			// The transaction also records the failure, so an unreadable context
			// only costs the failover.
			return nil, nil
		}
	}
	next := poolFailoverExclusion{
		RuntimeIDs: appendMissing(prior.Exclusion.RuntimeIDs, util.UUIDToString(failed.RuntimeID)),
		Accounts:   append([]string{}, prior.Exclusion.Accounts...),
	}
	// Runtimes that report the same account spend the same subscription.
	rt, err := q.GetAgentRuntime(ctx, failed.RuntimeID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("load exhausted runtime: %w", err)
	}
	if headroom := ParseRuntimeHeadroom(rt.Headroom); headroom != nil && headroom.QuotaAccount != "" {
		next.Accounts = appendMissing(next.Accounts, headroom.QuotaAccount)
	}
	candidates, err := q.ListPoolRuntimesWithQuota(ctx, db.ListPoolRuntimesWithQuotaParams{
		AgentID:            failed.AgentID,
		RuntimeStaleSecs:   RuntimeClaimFreshnessSeconds,
		ExcludedRuntimeIds: next.RuntimeIDs,
		ExcludedAccounts:   next.Accounts,
	})
	if err != nil {
		return nil, fmt.Errorf("list failover runtimes: %w", err)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	return json.Marshal(next)
}

func appendMissing(list []string, value string) []string {
	if slices.Contains(list, value) {
		return list
	}
	return append(slices.Clone(list), value)
}

// poolFailoverBudget is the attempt ceiling the child records, so the chain
// describes itself instead of showing attempt 3 of 2.
func poolFailoverBudget(t db.AgentTaskQueue) pgtype.Int4 {
	return pgtype.Int4{Int32: max(t.MaxAttempts, poolFailoverMaxAttempts), Valid: true}
}
