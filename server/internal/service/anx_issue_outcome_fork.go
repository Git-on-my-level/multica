package service

import (
	"context"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var anxAskID = regexp.MustCompile(`^event:[A-Za-z0-9_-]{1,128}$`)
var anxResponseID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ValidANXEventAskID accepts only the v1 form; ValidANXAskID also accepts Desk
// v2 IDs, for registering a wait.
func ValidANXEventAskID(value string) bool { return anxAskID.MatchString(value) }
func ValidANXAskID(value string) bool {
	return ValidANXEventAskID(value) || ValidDeskAskID(value)
}
func ValidANXResponseID(value string) bool { return anxResponseID.MatchString(value) }

// lockANXAskSerial orders first registration against delivery. A delivery
// that commits first remains available for the already-satisfied check.
func lockANXAskSerial(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('anx-outcome:' || $1::uuid::text || ':' || $2, 0))`, workspace, askID)
	return err
}

// RecordANXIssueOutcome uses the saved wakeup as the issue binding.
// The workspace-scoped fact also covers delivery before registration.
func RecordANXIssueOutcome(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID, responseID, status, outcome string) error {
	if err := lockANXAskSerial(ctx, tx, workspace, askID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		WITH delivered AS (
			INSERT INTO anx_issue_outcome (workspace_id, ask_id, response_event_id, status, outcome)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (workspace_id, ask_id) DO NOTHING
			RETURNING ask_id
		)
		UPDATE issue_wakeup w SET next_fire_at = now()
		FROM delivered d
		WHERE w.workspace_id=$1 AND w.enabled
		  AND w.condition->>'type'='anx_outcome' AND w.condition->>'ask_id'=d.ask_id
	`, workspace, askID, responseID, status, outcome)
	return err
}
