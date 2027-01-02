-- name: AppendWorkspaceEvent :exec
-- Takes the workspace write fence (see LockWorkspaceForDelete), so an append
-- cannot leave rows behind for a deleted workspace. Run it outside any other
-- transaction: append_workspace_event holds the workspace's cursor row until
-- commit, which is why migration 9015 dropped the capture triggers.
WITH live_workspace AS MATERIALIZED (
    SELECT id FROM workspace WHERE id = sqlc.arg('workspace_id')::uuid FOR KEY SHARE
)
SELECT append_workspace_event(
    live_workspace.id,
    sqlc.arg('source_id')::text,
    sqlc.arg('event_type')::text,
    sqlc.arg('aggregate_kind')::text,
    sqlc.arg('aggregate_id')::uuid,
    sqlc.narg('actor_type')::text,
    sqlc.narg('actor_id')::uuid,
    sqlc.arg('payload')::jsonb
)
FROM live_workspace;

-- name: ListWorkspaceEventsAfter :many
-- hidden_project_ids (see projectaccess) hides events by the current project
-- of their issue. For a viewer with hidden projects, an event whose issue is
-- gone or unknown is hidden too.
SELECT event.id, event.workspace_id, event.sequence, event.source_id, event.event_type, event.aggregate_kind,
       event.aggregate_id, event.actor_type, event.actor_id, event.occurred_at, event.payload
FROM workspace_event_outbox AS event
WHERE event.workspace_id = @workspace_id
  AND event.sequence > @after_sequence
  AND (COALESCE(cardinality(@event_types::text[]), 0) = 0 OR event.event_type = ANY(@event_types::text[]))
  AND (sqlc.narg('hidden_project_ids')::uuid[] IS NULL OR EXISTS (
      SELECT 1 FROM issue AS visible_issue
      WHERE visible_issue.workspace_id = event.workspace_id
        AND visible_issue.id = CASE event.aggregate_kind
            WHEN 'issue' THEN event.aggregate_id
            WHEN 'comment' THEN (event.payload->>'issue_id')::uuid
        END
        AND NOT (COALESCE(visible_issue.project_id, '00000000-0000-0000-0000-000000000000'::uuid) = ANY(sqlc.narg('hidden_project_ids')::uuid[]))
  ))
ORDER BY event.sequence ASC
LIMIT @result_limit;

-- name: GetWorkspaceEventBounds :one
SELECT COALESCE(
           (SELECT MIN(sequence) FROM workspace_event_outbox WHERE workspace_id = sqlc.arg('workspace_id')::uuid),
           (SELECT CASE WHEN last_sequence > 0 THEN last_sequence + 1 ELSE 0 END
              FROM workspace_event_cursor WHERE workspace_id = sqlc.arg('workspace_id')::uuid),
           0
       )::bigint AS min_sequence,
       COALESCE(
           (SELECT last_sequence FROM workspace_event_cursor WHERE workspace_id = sqlc.arg('workspace_id')::uuid),
           0
       )::bigint AS max_sequence;

-- name: DeleteWorkspaceEventsByWorkspace :exec
DELETE FROM workspace_event_outbox WHERE workspace_id = @workspace_id;

-- name: DeleteWorkspaceEventCursorByWorkspace :exec
DELETE FROM workspace_event_cursor WHERE workspace_id = @workspace_id;

-- name: ListWorkspaceEventCursorWorkspaces :many
SELECT workspace_id
FROM workspace_event_cursor
ORDER BY workspace_id;

-- name: CountPrunableWorkspaceEvents :one
WITH first_retained AS (
    SELECT MIN(sequence) AS sequence
    FROM workspace_event_outbox
    WHERE workspace_id = sqlc.arg('workspace_id')::uuid
      AND recorded_at >= sqlc.arg('cutoff')::timestamptz
)
SELECT COUNT(*)::bigint
FROM workspace_event_outbox event
CROSS JOIN first_retained
WHERE event.workspace_id = sqlc.arg('workspace_id')::uuid
  AND event.recorded_at < sqlc.arg('cutoff')::timestamptz
  AND (first_retained.sequence IS NULL OR event.sequence < first_retained.sequence);

-- name: PruneWorkspaceEventsBatch :one
WITH locked_cursor AS MATERIALIZED (
    SELECT workspace_id
    FROM workspace_event_cursor
    WHERE workspace_id = sqlc.arg('workspace_id')::uuid
    FOR UPDATE
),
first_retained AS MATERIALIZED (
    SELECT MIN(event.sequence) AS sequence
    FROM workspace_event_outbox event
    CROSS JOIN locked_cursor
    WHERE event.workspace_id = sqlc.arg('workspace_id')::uuid
      AND event.recorded_at >= sqlc.arg('cutoff')::timestamptz
),
candidates AS MATERIALIZED (
    SELECT event.id, event.sequence
    FROM workspace_event_outbox event
    CROSS JOIN locked_cursor
    CROSS JOIN first_retained
    WHERE event.workspace_id = sqlc.arg('workspace_id')::uuid
      AND event.recorded_at < sqlc.arg('cutoff')::timestamptz
      AND (first_retained.sequence IS NULL OR event.sequence < first_retained.sequence)
    ORDER BY event.sequence
    LIMIT sqlc.arg('batch_size')
),
deleted AS (
    DELETE FROM workspace_event_outbox event
    USING candidates
    WHERE event.id = candidates.id
    RETURNING event.sequence
)
SELECT COUNT(*)::bigint AS deleted_count,
       COALESCE(MIN(sequence), 0)::bigint AS first_deleted_sequence,
       COALESCE(MAX(sequence), 0)::bigint AS last_deleted_sequence
FROM deleted;
