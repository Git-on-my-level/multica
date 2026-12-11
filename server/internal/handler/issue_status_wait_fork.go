package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type statusWaitRegistration struct {
	member    pgtype.UUID
	reference string
}

// Older servers do not have this route, so a new CLI never silently applies a
// bare status change when it requests a typed wait.
func (h *Handler) UpdateIssueWait(w http.ResponseWriter, r *http.Request) {
	h.updateIssue(w, r, true)
}

func statusAcceptsTypedWait(status string) bool {
	return status == "waiting" || status == "blocked"
}

func typedWaitRequired(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.ConstraintName == "issue_typed_wait_required"
}

const typedWaitRequiredMessage = "entering blocked or waiting requires a typed condition; use issue status --wait-condition"

func (h *Handler) prepareStatusWait(w http.ResponseWriter, r *http.Request, workspaceID, status, reference string) *statusWaitRegistration {
	reference = strings.TrimSpace(reference)
	if reference == "" {
		writeError(w, http.StatusBadRequest, "wait_condition must specify a typed condition")
		return nil
	}
	kind, _, _ := strings.Cut(reference, ":")
	if status == "blocked" && (kind == "pr" || kind == "issue" || kind == "time" || kind == "property") {
		writeError(w, http.StatusBadRequest, "use waiting for scheduled and machine-checkable conditions")
		return nil
	}
	if strings.HasPrefix(reference, "anx:") && h.anxWaitWebhook.workspace != parseUUID(workspaceID) {
		writeError(w, http.StatusBadRequest, "ANX wait delivery is not configured for this workspace")
		return nil
	}
	actorType, actorID := h.resolveActor(r, requestUserID(r), workspaceID)
	originator := h.invokeOriginatorFromRequest(r, actorType, actorID)
	if originator == "" {
		writeError(w, http.StatusForbidden, "a human originator is required")
		return nil
	}
	return &statusWaitRegistration{member: parseUUID(originator), reference: reference}
}

func (h *Handler) registerStatusWait(ctx context.Context, tx pgx.Tx, q *db.Queries, issue db.Issue, source pgtype.UUID, wait *statusWaitRegistration) (db.Issue, func(), error) {
	svc := service.IssueWakeupService{Tasks: h.TaskService}
	rule, publish, err := svc.RegisterStatusWait(ctx, tx, q, issue, wait.member, source, wait.reference)
	if err != nil {
		return db.Issue{}, nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE issue
		SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object(
			'typed_wait_condition', $2::text, 'typed_wait_wakeup_id', $3::text),
			revision = revision + 1, updated_at = now()
		WHERE id = $1`, issue.ID, wait.reference, uuidToString(rule.ID))
	if err != nil {
		return db.Issue{}, nil, err
	}
	issue, err = q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
	return issue, publish, err
}
