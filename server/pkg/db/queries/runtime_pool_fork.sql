-- name: ListPoolRuntimesWithQuota :many
-- Returns the live, access-permitted runtimes in a pooled agent's pool that do
-- not report an exhausted subscription, minus the excluded runtimes and quota
-- accounts. Unlike ListMatchingOnlineRuntimeIDsForAgent it keeps a runtime that
-- is only momentarily short of CPU, RAM or slots: a queued task can wait that
-- out. Callers that need a free slot now inspect the returned headroom.
SELECT r.id, r.headroom
FROM agent a
JOIN agent_runtime r ON r.workspace_id = a.workspace_id
WHERE a.id = @agent_id
  AND a.runtime_id IS NULL
  AND a.runtime_selector IS NOT NULL
  AND a.archived_at IS NULL
  AND r.status = 'online'
  AND COALESCE(r.metadata->'offline_reason'->>'launcher_unavailable', 'false') <> 'true'
  AND COALESCE(r.last_seen_at, r.updated_at) >=
      now() - make_interval(secs => @runtime_stale_secs::double precision)
  AND r.provider = (a.runtime_selector->>'provider')
  AND r.capabilities @> COALESCE(a.runtime_selector->'requires', '[]'::jsonb)
  AND COALESCE((r.headroom->>'quota_admitting')::boolean, true)
  AND NOT r.id::text = ANY(@excluded_runtime_ids::text[])
  AND NOT COALESCE(r.headroom->>'quota_account' = ANY(@excluded_accounts::text[]), false)
  AND (
      r.visibility = 'public'
      OR (
          r.visibility = 'private'
          AND r.owner_id IS NOT NULL
          AND a.owner_id IS NOT NULL
          AND (
              r.owner_id = a.owner_id
              OR a.owner_id = ANY(r.shared_with)
              OR (
                  r.owner_id = ANY(private_runtime_policy_members(r.workspace_id))
                  AND a.owner_id = ANY(private_runtime_policy_members(r.workspace_id))
              )
          )
      )
  )
ORDER BY
    COALESCE(
        (SELECT MIN(ord)
         FROM jsonb_array_elements_text(COALESCE(a.runtime_selector->'priority_order', '[]'::jsonb)) WITH ORDINALITY AS p(tag, ord)
         WHERE r.capabilities @> jsonb_build_array(p.tag)),
        2147483647
    ) ASC,
    r.id ASC;

-- name: ListHeadroomBacklogCandidates :many
-- The best parked issue per idle pooled agent for the headroom backlog pull.
-- Only issues carrying the opt-in label qualify. An agent with a run waiting to
-- start is skipped: its pool has no spare capacity to give away.
WITH ranked AS (
    SELECT i.id, i.workspace_id, i.priority, i.position, i.created_at, a.id AS agent_id,
           row_number() OVER (
               PARTITION BY a.id
               ORDER BY CASE i.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END,
                        i.position, i.created_at, i.id
           ) AS rn
    FROM issue_label l
    JOIN issue_to_label il ON il.label_id = l.id
    JOIN issue i ON i.id = il.issue_id AND i.workspace_id = l.workspace_id
    JOIN agent a ON a.id = i.assignee_id AND a.workspace_id = i.workspace_id
    WHERE l.resource_type = 'issue'
      AND LOWER(l.name) = LOWER(@label_name::text)
      AND i.status = 'backlog'
      AND i.triage_state IS NULL
      AND i.assignee_type = 'agent'
      AND a.runtime_id IS NULL
      AND a.runtime_selector IS NOT NULL
      AND a.archived_at IS NULL
      AND NOT issue_has_open_blockers(i.workspace_id, i.id)
      AND NOT EXISTS (
          SELECT 1 FROM agent_task_queue t
          WHERE t.agent_id = a.id AND t.status IN ('queued', 'dispatched')
      )
      AND NOT EXISTS (
          SELECT 1 FROM agent_task_queue t
          WHERE t.issue_id = i.id
            AND t.status IN ('queued', 'dispatched', 'running', 'waiting_local_directory', 'deferred')
      )
      AND (
          SELECT count(*) FROM agent_task_queue t
          WHERE t.agent_id = a.id AND t.status IN ('running', 'waiting_local_directory')
      ) < a.max_concurrent_tasks
)
SELECT id, workspace_id, agent_id
FROM ranked
WHERE rn = 1
ORDER BY CASE priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END,
         created_at, id
LIMIT @max_candidates::int;

-- name: LockHeadroomBacklogIssue :one
-- Re-checks a candidate under lock, so an issue that was moved, reassigned or
-- unlabelled since it was listed is left alone.
SELECT i.* FROM issue i
WHERE i.id = @id
  AND i.workspace_id = @workspace_id
  AND i.status = 'backlog'
  AND i.triage_state IS NULL
  AND i.assignee_type = 'agent'
  AND i.assignee_id = @agent_id::uuid
  AND EXISTS (
      SELECT 1 FROM issue_to_label il
      JOIN issue_label l ON l.id = il.label_id
      WHERE il.issue_id = i.id
        AND l.resource_type = 'issue'
        AND l.workspace_id = i.workspace_id
        AND LOWER(l.name) = LOWER(@label_name::text)
  )
FOR NO KEY UPDATE OF i;
