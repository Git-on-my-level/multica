CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_autopilot_run_recovery_of
    ON autopilot_run (recovery_of_run_id) WHERE recovery_of_run_id IS NOT NULL;
