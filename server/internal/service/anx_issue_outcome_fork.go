package service

import (
	"context"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var anxAskID = regexp.MustCompile(`^event:[A-Za-z0-9_-]{1,128}$`)
var anxResponseID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func ValidANXAskID(value string) bool      { return anxAskID.MatchString(value) }
func ValidANXResponseID(value string) bool { return anxResponseID.MatchString(value) }

// RecordANXIssueOutcome retains the signed terminal event so a wait created
// after delivery is refused. The signed blocked-work list is the scope of the
// record. Answer text never reaches Multica.
func RecordANXIssueOutcome(ctx context.Context, tx pgx.Tx, workspace pgtype.UUID, askID, responseID, status string, issues []string) error {
	_, err := tx.Exec(ctx, `
		WITH delivered AS (
			INSERT INTO anx_issue_outcome (issue_id, ask_id, response_event_id, status)
			SELECT i.id, $2, $3, $4
			FROM issue i JOIN workspace w ON w.id=i.workspace_id
			WHERE i.workspace_id = $1
			  AND 'issue:'||w.issue_prefix||'-'||i.number = ANY($5::text[])
			ORDER BY i.id
			ON CONFLICT (issue_id, ask_id) DO NOTHING
			RETURNING issue_id
		)
		UPDATE issue_wakeup w SET next_fire_at = now()
		FROM delivered d
		WHERE w.issue_id=d.issue_id AND w.enabled
		  AND w.condition->>'type'='anx_outcome' AND w.condition->>'ask_id'=$2
	`, workspace, askID, responseID, status, issues)
	return err
}
