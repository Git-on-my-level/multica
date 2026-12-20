package handler

import (
	"log/slog"
	"net/http"

	"github.com/multica-ai/multica/server/internal/util"
)

// Fork contract (SCA-1754): scheduled runs of the agents listed here start
// with no human originator, so creating an issue wakeup answered 403 "a human
// originator is required".
//
// For these agents only, a live task-token run with no human originator may
// create (POST) a wakeup on behalf of the agent's owner. Every other check is
// unchanged: the owner must still be a workspace member who may invoke the
// target agent, and the active-wakeup limit, the timer-only interval and run
// depth caps still apply in IssueWakeupService. Updating (PUT), disabling,
// enabling, triggering and editing a wakeup still need a human originator.
//
// Rollback: empty this set (or revert the change).
var wakeupOwnerRunAgents = map[string]struct{}{
	"5473346e-3fe0-49fd-a634-23da3b3d6000": {},
	"00b186ff-42a6-4ec7-b244-5dafa60999ac": {},
	"18ff7693-04fa-4832-bdd9-1f7cf2d2d3ee": {},
}

// wakeupOwnerRunOriginator returns the owner of an allowlisted agent for its
// own live, originator-less task-token run, else "".
func (h *Handler) wakeupOwnerRunOriginator(r *http.Request, actorType, actorID string) string {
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
