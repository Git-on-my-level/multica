package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var statusWaitRepository = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func isIssueStatusWait(issue db.Issue, id pgtype.UUID) bool {
	return util.JSONObjectOrEmpty(issue.Metadata)["typed_wait_wakeup_id"] == util.UUIDToString(id)
}

// RegisterStatusWait shares the transaction holding the issue row. The caller
// publishes the activity only after the status and wakeup commit together.
func (s *IssueWakeupService) RegisterStatusWait(ctx context.Context, tx pgx.Tx, q *db.Queries, issue db.Issue, member, source pgtype.UUID, reference string) (db.IssueWakeup, func(), error) {
	if issue.AssigneeType.String != "agent" || !issue.AssigneeID.Valid {
		return db.IssueWakeup{}, nil, badCondition("a typed wait requires an agent assignee")
	}
	var existing pgtype.Text
	if err := tx.QueryRow(ctx, "SELECT metadata->>'typed_wait_wakeup_id' FROM issue WHERE id=$1", issue.ID).Scan(&existing); err != nil {
		return db.IssueWakeup{}, nil, err
	}
	if existing.Valid {
		return db.IssueWakeup{}, nil, badCondition("this status already has a typed wait")
	}
	in, err := statusWaitInput(ctx, tx, issue, reference)
	if err != nil {
		return db.IssueWakeup{}, nil, err
	}
	in.AgentID = util.UUIDToString(issue.AssigneeID)
	in.Instruction = "The typed wait " + reference + " is satisfied. Check its receipt and advance the issue."
	var publish func()
	out, err := s.saveForLockedIssue(ctx, tx, q, issue, member, source, pgtype.UUID{}, in, nil, true, func(activities []wakeupActivity) error {
		publish = func() { s.publishWakeupActivities(activities...) }
		return nil
	})
	return out, publish, err
}

func statusWaitInput(ctx context.Context, tx pgx.Tx, issue db.Issue, reference string) (WakeupInput, error) {
	kind, subject, ok := strings.Cut(reference, ":")
	if !ok || subject == "" || len(reference) > 1200 {
		return WakeupInput{}, badCondition("provide one typed wait condition")
	}
	var c WakeupCondition
	switch kind {
	case "time":
		at, err := time.Parse(time.RFC3339, subject)
		_, offset := at.Zone()
		if err != nil || offset != 0 {
			return WakeupInput{}, badCondition("time must be an RFC3339 instant in UTC")
		}
		return WakeupInput{Kind: "at", At: &at}, nil
	case "issue":
		key, state, ok := strings.Cut(subject, ":")
		if !ok {
			return WakeupInput{}, badCondition("expected issue:<issue-key>:<state>")
		}
		var id pgtype.UUID
		err := tx.QueryRow(ctx, `SELECT i.id FROM issue i JOIN workspace w ON w.id=i.workspace_id
			WHERE i.workspace_id=$1 AND upper(w.issue_prefix||'-'||i.number)=upper($2)`, issue.WorkspaceID, key).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return WakeupInput{}, badCondition("unknown issue")
		}
		if err != nil {
			return WakeupInput{}, err
		}
		c = WakeupCondition{Type: "other_issue", IssueID: util.UUIDToString(id), State: state}
	case "property":
		id, value, ok := strings.Cut(subject, "=")
		if !ok || strings.TrimSpace(value) == "" {
			return WakeupInput{}, badCondition("expected property:<property UUID>=<value>")
		}
		raw := json.RawMessage(value)
		if !json.Valid(raw) {
			raw, _ = json.Marshal(value)
		}
		c = WakeupCondition{Type: "issue_field", Field: "property", PropertyID: id, Value: raw}
	case "pr":
		pr, event, _ := strings.Cut(subject, ":")
		repo, prNumber, _ := strings.Cut(pr, "#")
		number, err := strconv.ParseInt(prNumber, 10, 32)
		if err != nil || number < 1 || !statusWaitRepository.MatchString(repo) || (event != "merged" && event != "checks") {
			return WakeupInput{}, badCondition("expected pr:<owner/repository#number>:<merged|checks>")
		}
		id, err := statusWaitPullRequest(ctx, tx, issue.ID, repo, int32(number))
		if err != nil {
			return WakeupInput{}, err
		}
		if event == "checks" {
			event = "checks_finished"
		}
		c = WakeupCondition{Type: "pull_request", PullRequestID: util.UUIDToString(id), Event: event}
	case "anx":
		c = WakeupCondition{Type: "anx_outcome", AskID: subject}
	default:
		return WakeupInput{}, badCondition(fmt.Sprintf("unsupported typed wait %q", kind))
	}
	raw, err := json.Marshal(c)
	return WakeupInput{Kind: "event", Condition: raw}, err
}

func statusWaitPullRequest(ctx context.Context, tx pgx.Tx, issue pgtype.UUID, repository string, number int32) (pgtype.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT pr.id FROM github_pull_request pr
		JOIN issue_pull_request link ON link.pull_request_id=pr.id
		WHERE link.issue_id=$1 AND lower(pr.repo_owner||'/'||pr.repo_name)=lower($2) AND pr.pr_number=$3
		UNION ALL SELECT pr.id FROM vcs_pull_request pr
		JOIN issue_vcs_pull_request link ON link.pull_request_id=pr.id
		WHERE link.issue_id=$1 AND pr.repo_owner||'/'||pr.repo_name=$2 AND pr.pr_number=$3
		LIMIT 2`, issue, repository, number)
	if err != nil {
		return pgtype.UUID{}, err
	}
	id, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[pgtype.UUID])
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, pgx.ErrTooManyRows) {
		return pgtype.UUID{}, badCondition("the referenced pull request must uniquely match a link on this issue")
	}
	return id, err
}
