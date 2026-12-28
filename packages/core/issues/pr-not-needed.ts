import type { TimelineEntry } from "../types/activity";

export function prNotNeededDetails(details: TimelineEntry["details"]) {
  const prs = details?.pull_requests;
  const reason = details?.pr_not_needed_reason;
  return {
    prs: Array.isArray(prs)
      ? prs.filter((pr) => typeof pr === "string" && pr.trim()).join(", ") || "?"
      : "?",
    reason: typeof reason === "string" && reason.trim() ? reason.trim() : "?",
  };
}
