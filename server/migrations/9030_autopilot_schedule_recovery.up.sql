ALTER TABLE autopilot_run
    ADD COLUMN schedule_revision text,
    ADD COLUMN schedule_recovery_suppressed boolean NOT NULL DEFAULT false,
    ADD COLUMN recovery_of_run_id uuid,
    ADD COLUMN recovery_planned_at timestamptz,
    ADD CONSTRAINT autopilot_run_recovery_identity CHECK (
        (recovery_of_run_id IS NULL AND recovery_planned_at IS NULL)
        OR (recovery_of_run_id IS NOT NULL AND recovery_planned_at IS NOT NULL
            AND source = 'schedule' AND planned_at IS NULL)
    );

ALTER TABLE agent_task_queue
    ADD COLUMN autopilot_overload_without_output boolean NOT NULL DEFAULT false;
