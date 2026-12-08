package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// agentInboxIdentity resolves only the agent bound to the authenticated task
// token. Client-supplied identity headers are stripped and re-stamped by Auth.
func (h *Handler) agentInboxIdentity(w http.ResponseWriter, r *http.Request, workspaceID pgtype.UUID) (pgtype.UUID, bool) {
	if r.Header.Get("X-Actor-Source") != "task_token" {
		writeError(w, http.StatusForbidden, "agent inbox requires an agent task token")
		return pgtype.UUID{}, false
	}
	agentID, err := util.ParseUUID(r.Header.Get("X-Agent-ID"))
	if err != nil {
		writeError(w, http.StatusForbidden, "agent inbox requires an agent task token")
		return pgtype.UUID{}, false
	}
	taskID, err := util.ParseUUID(r.Header.Get("X-Task-ID"))
	if err != nil {
		writeError(w, http.StatusForbidden, "agent inbox requires an agent task token")
		return pgtype.UUID{}, false
	}
	if _, err := h.Queries.GetAgentInWorkspace(r.Context(), db.GetAgentInWorkspaceParams{ID: agentID, WorkspaceID: workspaceID}); errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "agent inbox requires the current agent task")
		return pgtype.UUID{}, false
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve agent inbox identity")
		return pgtype.UUID{}, false
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (task.AgentID != agentID || task.Status != "running")) {
		writeError(w, http.StatusForbidden, "agent inbox requires the current agent task")
		return pgtype.UUID{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to resolve agent inbox identity")
		return pgtype.UUID{}, false
	}
	return agentID, true
}

// ListAgentInbox returns active notifications addressed to the running agent,
// rather than the runtime owner's member inbox.
func (h *Handler) ListAgentInbox(w http.ResponseWriter, r *http.Request) {
	r, cancel := h.inboxReadRequest(r)
	defer cancel()
	if _, ok := requireUserID(w, r); !ok {
		return
	}
	workspaceID := ctxWorkspaceID(r.Context())
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	agentID, ok := h.agentInboxIdentity(w, r, wsUUID)
	if !ok {
		return
	}
	hidden, ok := h.requestInboxHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}
	items, err := runInboxRead(r.Context(), h, "agent_list", func(ctx context.Context, q *db.Queries) ([]db.ListInboxItemsRow, error) {
		return q.ListInboxItems(ctx, db.ListInboxItemsParams{
			WorkspaceID: wsUUID, RecipientType: "agent", RecipientID: agentID, HiddenProjectIds: hidden.Param(), RowLimit: inbox.ActiveLimit,
		})
	})
	if err != nil {
		writeInboxReadError(w, err, "failed to list agent inbox")
		return
	}
	issuePrefix := h.getIssuePrefix(r.Context(), wsUUID)
	resp := make([]InboxItemResponse, len(items))
	for i, item := range items {
		resp[i] = inboxRowToResponse(item, issuePrefix)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) CountAgentInbox(w http.ResponseWriter, r *http.Request) {
	r, cancel := h.inboxReadRequest(r)
	defer cancel()
	if _, ok := requireUserID(w, r); !ok {
		return
	}
	workspaceID := ctxWorkspaceID(r.Context())
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	agentID, ok := h.agentInboxIdentity(w, r, wsUUID)
	if !ok {
		return
	}
	hidden, ok := h.requestInboxHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}
	count, err := runInboxRead(r.Context(), h, "agent_unread_count", func(ctx context.Context, q *db.Queries) (int64, error) {
		return q.CountUnreadInbox(ctx, db.CountUnreadInboxParams{
			WorkspaceID: wsUUID, RecipientType: "agent", RecipientID: agentID, HiddenProjectIds: hidden.Param(),
		})
	})
	if err != nil {
		writeInboxReadError(w, err, "failed to count agent inbox")
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"count": count})
}

func (h *Handler) MarkAgentInboxRead(w http.ResponseWriter, r *http.Request) {
	r, cancel := h.inboxReadRequest(r)
	defer cancel()
	if _, ok := requireUserID(w, r); !ok {
		return
	}
	workspaceID := ctxWorkspaceID(r.Context())
	wsUUID, ok := parseUUIDOrBadRequest(w, workspaceID, "workspace id")
	if !ok {
		return
	}
	agentID, ok := h.agentInboxIdentity(w, r, wsUUID)
	if !ok {
		return
	}
	itemID, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "id"), "id")
	if !ok {
		return
	}
	prev, err := h.Queries.GetInboxItemInWorkspace(r.Context(), db.GetInboxItemInWorkspaceParams{ID: itemID, WorkspaceID: wsUUID})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (prev.RecipientType != "agent" || prev.RecipientID != agentID)) {
		writeError(w, http.StatusNotFound, "inbox item not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load agent inbox item")
		return
	}
	hidden, ok := h.requestInboxHiddenProjects(w, r, workspaceID)
	if !ok {
		return
	}
	if prev.IssueID.Valid {
		issue, issueErr := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{ID: prev.IssueID, WorkspaceID: wsUUID})
		if issueErr == nil && !hidden.CanSeeProject(issue.ProjectID) {
			writeError(w, http.StatusNotFound, "inbox item not found")
			return
		}
		if issueErr != nil && !errors.Is(issueErr, pgx.ErrNoRows) {
			writeError(w, http.StatusInternalServerError, "failed to verify agent inbox item access")
			return
		}
	}
	row, err := h.Queries.MarkInboxRead(r.Context(), prev.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to mark read")
		return
	}
	item := row.InboxItem
	count := row.SiblingsRead + changedCount(!prev.Read)
	logAgentInboxWrite(r, "read", "item_id", uuidToString(item.ID), "count", count)
	h.publish(protocol.EventInboxRead, uuidToString(item.WorkspaceID), "agent", uuidToString(agentID), map[string]any{
		"item_id": uuidToString(item.ID), "recipient_id": uuidToString(item.RecipientID),
	})
	resp := h.enrichInboxResponse(r.Context(), inboxToResponse(item), item.IssueID)
	writeJSON(w, http.StatusOK, inboxWriteResponse{resp, count})
}
