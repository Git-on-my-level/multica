package handler

import (
	"log/slog"
	"net/http"

	"github.com/multica-ai/multica/server/internal/util"
)

// Fork contract (David, 2026-12-20, ANX ev_c442bd3e99772a45dd49caa6fca11e2e):
// scheduled owner runs on Omi Control start with no human originator, so
// `multica issue wakeup create` answered 403 "a human originator is required"
// and their merge-return and follow-up wakeups could not be registered.
//
// For the agents listed here only, a live run that carries no human
// originator registers the wakeup on behalf of the agent's owner. Every
// other check is unchanged: the owner must still be a workspace member who
// may invoke the target agent, and the active-wakeup limit, the timer-only
// interval and run depth caps still apply in IssueWakeupService. A run that
// does carry a human originator keeps using that human. Only wakeup create
// and update take this path; disable, enable, trigger and instruction edits
// still need a human originator.
//
// Rollback: empty this set (or revert the change) to restore the human
// originator requirement for these runs.
var wakeupOwnerRunAgents = map[string]string{
	"5473346e-3fe0-49fd-a634-23da3b3d6000": "Omi Control Hermes: Pipeline, Margin and Flow owner",
	"00b186ff-42a6-4ec7-b244-5dafa60999ac": "Omi Control Release: Release owner",
	"18ff7693-04fa-4832-bdd9-1f7cf2d2d3ee": "Omi Control Owners (Haiku): Churn owner and goal framing reviews",
}

// wakeupOriginatorFromRequest is invokeOriginatorFromRequest, plus the owner
// of an allowlisted agent for its own live, originator-less task-token run.
func (h *Handler) wakeupOriginatorFromRequest(r *http.Request, actorType, actorID string) string {
	if originator := h.invokeOriginatorFromRequest(r, actorType, actorID); originator != "" {
		return originator
	}
	// Only a server-stamped task token proves the agent identity; a member
	// credential that sends agent headers must not borrow the agent owner.
	if actorType != "agent" || r.Header.Get("X-Actor-Source") != "task_token" {
		return ""
	}
	if _, ok := wakeupOwnerRunAgents[actorID]; !ok {
		return ""
	}
	taskID, err := util.ParseUUID(r.Header.Get("X-Task-ID"))
	if err != nil {
		return ""
	}
	task, err := h.Queries.GetAgentTask(r.Context(), taskID)
	if err != nil || isTerminalTaskStatus(task.Status) || task.OriginatorUserID.Valid || uuidToString(task.AgentID) != actorID {
		return ""
	}
	agent, err := h.Queries.GetAgent(r.Context(), task.AgentID)
	if err != nil || !agent.OwnerID.Valid || agent.ArchivedAt.Valid {
		return ""
	}
	owner := uuidToString(agent.OwnerID)
	slog.InfoContext(r.Context(), "issue wakeup attributed to agent owner", "agent_id", actorID, "task_id", uuidToString(task.ID), "owner_id", owner)
	return owner
}
