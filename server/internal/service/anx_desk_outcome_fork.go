package service

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// Desk v2 IDs are opaque and never carry the v1 "event:" prefix, so the two
// protocols cannot write the same anx_issue_outcome row.
var (
	deskAskID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	deskDeliveryID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,200}$`)
)

func ValidDeskAskID(value string) bool      { return deskAskID.MatchString(value) }
func ValidDeskDeliveryID(value string) bool { return deskDeliveryID.MatchString(value) }

// maxDeskTextRunes keeps the answer inside a run's wakeup note, which drops
// the whole fact when it is oversized.
const maxDeskTextRunes = 4000

const (
	deskReplyEvent  = "anx.desk.reply"
	deskAnswerEvent = "anx.desk.answer_changed"
	deskReopenEvent = "anx.desk.reopened"
)

// DeskAnswer is the typed human answer. The comment is a separate note and is
// never merged into the response text.
type DeskAnswer struct {
	OptionID         string    `json:"option_id,omitempty"`
	ResponseText     string    `json:"response_text"`
	Comment          string    `json:"comment,omitempty"`
	ProposalRevision int64     `json:"proposal_revision,omitempty"`
	Assurance        int       `json:"assurance,omitempty"`
	Human            string    `json:"human,omitempty"`
	CreatedAt        time.Time `json:"created_at,omitzero"`
	Truncated        bool      `json:"truncated,omitempty"`
}

// DeskThreadState is a thread as Desk reported it. A closed thread without an
// answer was resolved undecided, which never carries approval.
type DeskThreadState struct {
	Version     int64       `json:"version"`
	Closed      bool        `json:"-"`
	CloseReason string      `json:"close_reason,omitempty"`
	Answer      *DeskAnswer `json:"answer,omitempty"`
}

type DeskReply struct {
	Body      string    `json:"body"`
	Human     string    `json:"human,omitempty"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	Truncated bool      `json:"truncated,omitempty"`
}

func clipDeskText(value string) (string, bool) {
	runes := []rune(value)
	if len(runes) <= maxDeskTextRunes {
		return value, false
	}
	return string(runes[:maxDeskTextRunes]), true
}

// RecordDeskThreadState makes the stored outcome match the thread. It depends
// on the state rather than the event, so replays change nothing and an event
// that arrives late cannot restore an older answer.
func RecordDeskThreadState(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID, deliveryID string, thread DeskThreadState) error {
	if err := lockANXAskSerial(ctx, tx, workspace, askID); err != nil {
		return err
	}
	var stored DeskThreadState
	var storedStatus, storedOutcome string
	err := tx.QueryRow(ctx, `SELECT status, outcome FROM anx_issue_outcome
		WHERE workspace_id=$1 AND ask_id=$2`, workspace, askID).Scan(&storedStatus, &storedOutcome)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if exists {
		if err := json.Unmarshal([]byte(storedOutcome), &stored); err != nil {
			return err
		}
		if stored.Version > thread.Version {
			return nil
		}
	}
	if !thread.Closed {
		if !exists {
			return nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM anx_issue_outcome WHERE workspace_id=$1 AND ask_id=$2`, workspace, askID); err != nil {
			return err
		}
		return queueDeskWakeups(ctx, tx, workspace, askID, deliveryID, deskReopenEvent, true,
			"The human reopened Desk ask "+askID+", so its earlier answer no longer stands. Read the thread before continuing work that relied on it.", nil)
	}
	status := "withdrawn"
	if thread.Answer != nil {
		status = "answered"
		var clippedText, clippedComment bool
		answer := *thread.Answer
		answer.ResponseText, clippedText = clipDeskText(answer.ResponseText)
		answer.Comment, clippedComment = clipDeskText(answer.Comment)
		answer.Truncated = clippedText || clippedComment
		thread.Answer = &answer
	}
	before, _ := json.Marshal(stored.Answer)
	after, _ := json.Marshal(thread.Answer)
	if exists && storedStatus == status && string(before) == string(after) {
		return nil
	}
	outcome, err := json.Marshal(thread)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO anx_issue_outcome (workspace_id, ask_id, response_event_id, status, outcome)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (workspace_id, ask_id) DO UPDATE SET
			response_event_id=EXCLUDED.response_event_id, status=EXCLUDED.status,
			outcome=EXCLUDED.outcome, received_at=now()`, workspace, askID, deliveryID, status, string(outcome)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE issue_wakeup SET next_fire_at=now()
		WHERE workspace_id=$1 AND enabled AND condition->>'type'='anx_outcome' AND condition->>'ask_id'=$2`, workspace, askID); err != nil {
		return err
	}
	// A wait that already fired is spent, so its agent needs another wakeup
	// to learn that the answer changed.
	return queueDeskWakeups(ctx, tx, workspace, askID, deliveryID, deskAnswerEvent, true,
		"The answer to Desk ask "+askID+" changed after its wait fired. Use the current answer below and correct any work that relied on the earlier one.",
		map[string]any{"status": status, "answer": thread.Answer, "close_reason": thread.CloseReason})
}

// QueueDeskReply wakes each waiting issue's agent with a human follow-up. The
// ask is still undecided, so the wait itself stays armed.
func QueueDeskReply(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID, deliveryID string, reply DeskReply) error {
	if err := lockANXAskSerial(ctx, tx, workspace, askID); err != nil {
		return err
	}
	reply.Body, reply.Truncated = clipDeskText(reply.Body)
	return queueDeskWakeups(ctx, tx, workspace, askID, deliveryID, deskReplyEvent, false,
		"The human replied on Desk ask "+askID+" without deciding it. Answer on the Desk thread. The wait on this issue is still armed, so leave the issue status unchanged unless you no longer need the decision.",
		map[string]any{"reply": reply})
}

// queueDeskWakeups gives each bound issue a separate one-shot wakeup. The
// typed wait fires only once, so recording the input on it would end the wait.
// The ID derives from the delivery, which makes a retry a no-op. The caller
// holds the ask lock.
func queueDeskWakeups(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID, deliveryID, event string, spentOnly bool, instruction string, facts map[string]any) error {
	// A disabled wait that never fired was cancelled or left behind.
	rows, err := tx.Query(ctx, `SELECT * FROM (
			SELECT DISTINCT ON (issue_id) id, issue_id, agent_id, created_by, source_task_id, enabled
			FROM issue_wakeup
			WHERE workspace_id=$1 AND condition->>'type'='anx_outcome' AND condition->>'ask_id'=$2
			  AND (enabled OR last_task_id IS NOT NULL)
			ORDER BY issue_id, enabled DESC, created_at DESC
		) wait WHERE NOT ($3 AND enabled)`, workspace, askID, spentOnly)
	if err != nil {
		return err
	}
	type waitRow struct {
		ID, IssueID, AgentID, CreatedBy, SourceTaskID pgtype.UUID
		Enabled                                       bool
	}
	waits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[waitRow])
	if err != nil {
		return err
	}
	payload := map[string]any{"thread_id": askID, "event_id": deliveryID}
	for key, value := range facts {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	q := db.New(tx)
	for _, wait := range waits {
		id := pgtype.UUID{Bytes: uuid.NewSHA1(wait.IssueID.Bytes, []byte("anx-desk:"+deliveryID)), Valid: true}
		var queued bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM issue_wakeup WHERE id=$1)", id).Scan(&queued); err != nil {
			return err
		}
		if queued {
			continue
		}
		wakeup, err := q.CreateIssueWakeup(ctx, db.CreateIssueWakeupParams{
			ID: id, WorkspaceID: workspace, IssueID: wait.IssueID, AgentID: wait.AgentID,
			CreatedBy: wait.CreatedBy, SourceTaskID: wait.SourceTaskID, Instruction: instruction,
			Kind: "event", Mode: "once", EventTypes: []string{event}, Timezone: "UTC",
		})
		if err != nil {
			return err
		}
		if _, err := q.RecordWakeupReceipt(ctx, db.RecordWakeupReceiptParams{
			ID: dbid.NewV7(), WakeupID: wakeup.ID, Revision: wakeup.Revision,
			EventKey: deliveryID, EventType: event, Payload: raw,
		}); err != nil {
			return err
		}
	}
	return nil
}

func evaluateANXOutcome(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID string) (bool, string, map[string]any, error) {
	var status, responseID, outcome string
	err := tx.QueryRow(ctx, `SELECT status, response_event_id, outcome FROM anx_issue_outcome
		WHERE workspace_id=$1 AND ask_id=$2`, workspace, askID).Scan(&status, &responseID, &outcome)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil, nil
	}
	if err != nil {
		return false, "", nil, err
	}
	observed := map[string]any{"ask_id": askID, "status": status, "response_event_id": responseID, "outcome": outcome}
	if ValidDeskAskID(askID) {
		var thread DeskThreadState
		if err := json.Unmarshal([]byte(outcome), &thread); err != nil {
			return false, "", nil, err
		}
		delete(observed, "outcome")
		observed["close_reason"] = thread.CloseReason
		if thread.Answer != nil {
			observed["answer"] = thread.Answer
		}
	}
	return true, "anx:" + responseID, observed, nil
}
