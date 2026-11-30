-- name: GetAutopilotScheduleRuleHeads :many
-- Equal newest timestamps are ambiguous and cannot fence replay.
SELECT id, created_at FROM autopilot_rule_version
WHERE workspace_id = $1 AND autopilot_id = $2
ORDER BY created_at DESC
LIMIT 2;

-- name: ListDueAutopilotScheduleRecoveries :many
SELECT original.id
FROM autopilot_run original
JOIN agent_task_queue task ON task.id = original.task_id AND task.autopilot_run_id = original.id
WHERE task.autopilot_overload_without_output
  AND original.source = 'schedule' AND original.status = 'failed'
  AND original.failure_reason = 'provider.rate-limit: Service temporarily overloaded'
  AND NOT original.schedule_recovery_suppressed
  AND original.schedule_revision IS NOT NULL AND original.recovery_of_run_id IS NULL
  AND original.planned_at IS NOT NULL AND original.result IS NULL AND original.task_id IS NOT NULL
  AND original.completed_at BETWEEN sqlc.arg('earliest') AND sqlc.arg('latest')
  AND NOT EXISTS (
      SELECT 1 FROM autopilot_run recovery WHERE recovery.recovery_of_run_id = original.id
  )
ORDER BY original.completed_at, original.id
LIMIT 32;

-- name: GetEligibleAutopilotScheduleRecoveryTask :one
-- Recheck inside the admission transaction. A daemon's explicit receipt covers
-- output that could have been dropped by the best-effort transcript transport.
SELECT task.*
FROM autopilot_run original
JOIN agent_task_queue task ON task.id = original.task_id AND task.autopilot_run_id = original.id
WHERE original.id = sqlc.arg('original_id')
  AND original.source = 'schedule' AND original.status = 'failed'
  AND original.failure_reason = 'provider.rate-limit: Service temporarily overloaded'
  AND NOT original.schedule_recovery_suppressed
  AND original.schedule_revision IS NOT NULL AND original.recovery_of_run_id IS NULL
  AND original.planned_at IS NOT NULL AND original.result IS NULL
  AND original.completed_at BETWEEN sqlc.arg('earliest') AND sqlc.arg('latest')
  AND task.status = 'failed' AND task.result IS NULL AND task.autopilot_overload_without_output
  AND COALESCE(task.branch_name, '') = ''
  AND task.error = original.failure_reason
  AND task.failure_reason = 'agent_error.provider_capacity_or_rate_limit'
  AND NOT EXISTS (
      SELECT 1 FROM task_message m WHERE m.task_id = task.id
        AND (m.type <> 'error' OR m.content IS DISTINCT FROM original.failure_reason
             OR m.tool IS NOT NULL OR m.input IS NOT NULL OR m.output IS NOT NULL)
  )
  AND NOT EXISTS (
      SELECT 1 FROM agent_task_queue retry WHERE retry.retry_of_task_id = task.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM autopilot_run successor WHERE successor.autopilot_id = original.autopilot_id
        AND (
          ((successor.planned_at > original.planned_at OR successor.created_at >= original.created_at)
            AND successor.id <> original.id
            AND successor.status IN ('pending', 'issue_created', 'running', 'completed'))
          OR (successor.source = 'manual' AND successor.status IN ('pending', 'issue_created', 'running'))
        )
  )
  AND NOT EXISTS (
      SELECT 1 FROM autopilot_run recovery WHERE recovery.recovery_of_run_id = original.id
  );

-- name: SuppressAutopilotScheduleRecovery :exec
-- A terminally ineligible original leaves future bounded batches. Keep its
-- status, failure, revision and occurrence available for readback.
UPDATE autopilot_run original SET schedule_recovery_suppressed = true
WHERE original.id = sqlc.arg('original_id')
  AND NOT original.schedule_recovery_suppressed
  AND NOT EXISTS (
      SELECT 1 FROM autopilot_run recovery WHERE recovery.recovery_of_run_id = sqlc.arg('original_id')
  );

-- name: AutopilotScheduleRecoveryClock :one
SELECT statement_timestamp()::timestamptz;
