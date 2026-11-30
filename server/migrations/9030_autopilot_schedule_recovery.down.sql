ALTER TABLE agent_task_queue DROP COLUMN autopilot_overload_without_output;

ALTER TABLE autopilot_run
    DROP CONSTRAINT autopilot_run_recovery_identity,
    DROP COLUMN recovery_planned_at,
    DROP COLUMN recovery_of_run_id,
    DROP COLUMN schedule_recovery_suppressed,
    DROP COLUMN schedule_revision;
