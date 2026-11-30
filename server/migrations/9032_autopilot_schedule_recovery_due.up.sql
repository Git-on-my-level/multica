CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_autopilot_run_recovery_due
    ON autopilot_run (completed_at, id)
    WHERE source = 'schedule' AND status = 'failed'
      AND failure_reason = 'provider.rate-limit: Service temporarily overloaded'
      AND NOT schedule_recovery_suppressed
      AND schedule_revision IS NOT NULL AND recovery_of_run_id IS NULL
      AND planned_at IS NOT NULL AND result IS NULL AND task_id IS NOT NULL;
