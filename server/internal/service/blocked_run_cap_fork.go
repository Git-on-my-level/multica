package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The no-progress run cap. Every wake of an issue that stays blocked costs a
// run, and wakeups, agent comments, recoveries and retries can each start the
// next one. Once BlockedRunCap runs in a row have left a blocked issue where it
// was, nothing automatic starts another. GetBlockedIssueNoProgressRuns defines
// progress. People are never refused: a member's comment, assignment, rerun,
// app decision or "wake now" always runs.

// DefaultBlockedRunCap is how many runs a blocked issue gets without progress.
const DefaultBlockedRunCap = 5

// ErrBlockedRunCap refuses an automatic run on a blocked issue that reached its
// no-progress cap. Match it with errors.Is; BlockedRunCapError has the numbers.
var ErrBlockedRunCap = errors.New("the blocked issue reached its no-progress run cap")

// BlockedRunCapError is the refusal as returned by the queue doors.
type BlockedRunCapError struct {
	Cap int32
}

func (e *BlockedRunCapError) Error() string {
	return fmt.Sprintf("no_progress_run_cap: the last %d runs left this issue blocked without progress, so automatic runs are paused; a member's comment or rerun, a status or blocker change, or a push to a linked pull request resumes them", e.Cap)
}

func (e *BlockedRunCapError) Unwrap() error { return ErrBlockedRunCap }

// guardBlockedRunCap refuses an automatic run once the issue used up its cap.
// Pass human when a person asked for this run. A zero cap turns the check off.
//
// The count is read without a lock: runs of different agents admitted at the
// same moment can pass the cap together, by at most one run per agent.
func (s *TaskService) guardBlockedRunCap(ctx context.Context, q *db.Queries, issueID pgtype.UUID, human bool) error {
	if human || s.BlockedRunCap <= 0 || !issueID.Valid {
		return nil
	}
	runs, err := q.GetBlockedIssueNoProgressRuns(ctx, db.GetBlockedIssueNoProgressRunsParams{IssueID: issueID, MaxRuns: s.BlockedRunCap})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("count no-progress runs: %w", err)
	}
	if runs >= s.BlockedRunCap {
		return &BlockedRunCapError{Cap: s.BlockedRunCap}
	}
	return nil
}

// humanStartsRun reports whether a person asked for the run being queued. An
// agent's rerun can inherit a member's old comment; that is not the member
// asking again.
func humanStartsRun(attr attribution.Result, actor RunActor, rerunOfTaskID pgtype.UUID) bool {
	return attr.HumanAction && (actor.UserID.Valid || !rerunOfTaskID.Valid)
}

func wakeupLastError(err error) pgtype.Text {
	return pgtype.Text{String: err.Error(), Valid: true}
}

// deferCappedWakeup keeps a rule's inputs and looks again later, so what it
// waited for is not lost: it fires once the issue makes progress or a person
// steps in. The reason shows on the rule as its last error.
func deferCappedWakeup(ctx context.Context, q *db.Queries, w db.IssueWakeup, next pgtype.Timestamptz, now time.Time, reason error) error {
	retryAt := now.Add(wakeupBlockedRetry)
	if next.Valid && next.Time.After(now) && next.Time.Before(retryAt) {
		retryAt = next.Time
	}
	if w.ExpiresAt.Valid && w.ExpiresAt.Time.After(now) && w.ExpiresAt.Time.Before(retryAt) {
		retryAt = w.ExpiresAt.Time
	}
	lastError := wakeupLastError(reason)
	if err := q.AdvanceIssueWakeup(ctx, db.AdvanceIssueWakeupParams{
		ID: w.ID, Enabled: w.Enabled, LastError: lastError,
		NextFireAt: pgtype.Timestamptz{Time: retryAt, Valid: true},
	}); err != nil {
		return err
	}
	if w.LastError != lastError {
		slog.InfoContext(ctx, "issue wakeup deferred", "action", "deferred", "reason", "no_progress_run_cap",
			"wakeup_id", util.UUIDToString(w.ID), "issue_id", util.UUIDToString(w.IssueID), "agent_id", util.UUIDToString(w.AgentID))
	}
	return nil
}
