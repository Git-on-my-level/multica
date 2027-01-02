package service

import "github.com/jackc/pgx/v5/pgtype"

// A timer that is held or skipped says so on the rule (last_error) and in the
// issue timeline. A held rule is looked at again every 30 seconds, so the
// timeline entry is written only when last_error does not show the hold yet;
// the run that ends the hold clears it.
const (
	wakeupReasonBlocked    = "issue_blocked"
	wakeupReasonTimerLimit = "timer_rate_limit"
)

var (
	wakeupHeldBlocked       = pgtype.Text{String: "Held: the issue is blocked. The timer fires once the issue leaves blocked.", Valid: true}
	wakeupSkippedTimerLimit = pgtype.Text{String: "Skipped: the deadline passed while another timer run of this agent on this issue was less than 2 hours old.", Valid: true}
)
