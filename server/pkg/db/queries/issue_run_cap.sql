-- name: GetBlockedIssueNoProgressRuns :one
-- How many runs have started on a blocked issue since it last made progress,
-- counted up to max_runs. Zero for an issue in any other status.
--
-- Derived from facts other writers already record, so there is no counter to
-- reset, race or drift, and it holds across server restarts. Progress is the
-- latest of:
--   the issue's own status change;
--   a comment by a member, or a run a member started (human_started) or decided
--   on (app_action_request). Automatic retries copy their parent's context, so
--   they are left out;
--   a blocker added, or ended, and the run that answers a released wait, which
--   also stands for blockers that were removed;
--   a pull request linked, or a new commit on a linked one.
-- Each time is the database clock at the event; a run that sets the status to
-- blocked started before that change and does not count.
--
-- A queued run has not cost anything yet and a cancelled one was stopped on
-- purpose; neither counts.
SELECT (CASE WHEN i.status <> 'blocked' THEN 0 ELSE (
    SELECT count(*) FROM (
        SELECT 1 FROM agent_task_queue t
        WHERE t.issue_id = i.id
          AND t.status <> 'cancelled'
          AND t.started_at > GREATEST(
              i.status_changed_at,
              (SELECT max(c.created_at) FROM comment c
               WHERE c.issue_id = i.id AND c.author_type = 'member'),
              (SELECT max(h.created_at) FROM agent_task_queue h
               WHERE h.issue_id = i.id AND h.parent_task_id IS NULL AND h.auto_retry_reason IS NULL
                 AND (h.context->>'human_started' = 'true'
                      OR h.trigger_evidence_kind = 'app_action_request'
                      OR h.context->>'wakeup_system' = 'blockers_done')),
              (SELECT max(b.created_at) FROM issue_blocker b
               WHERE b.workspace_id = i.workspace_id AND b.issue_id = i.id),
              (SELECT max(bi.status_changed_at)
               FROM effective_issue_blocker b
               JOIN issue bi ON bi.id = b.blocker_issue_id AND bi.workspace_id = b.workspace_id
               WHERE b.workspace_id = i.workspace_id AND b.issue_id = i.id
                 AND (bi.status IN ('done', 'cancelled') OR EXISTS (
                     SELECT 1 FROM issue_status s
                     WHERE s.workspace_id = bi.workspace_id AND s.key = bi.status AND s.category IN ('done', 'closed')))),
              (SELECT max(GREATEST(l.linked_at, pr.head_changed_at))
               FROM issue_pull_request l JOIN github_pull_request pr ON pr.id = l.pull_request_id
               WHERE l.issue_id = i.id),
              (SELECT max(GREATEST(l.linked_at, pr.head_changed_at))
               FROM issue_vcs_pull_request l JOIN vcs_pull_request pr ON pr.id = l.pull_request_id
               WHERE l.issue_id = i.id)
          )
        LIMIT sqlc.arg(max_runs)::int
    ) runs
) END)::int AS runs
FROM issue i
WHERE i.id = sqlc.arg(issue_id);
