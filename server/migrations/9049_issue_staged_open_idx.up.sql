-- The startup backfill of blockers_done wakeups looks for open sub-issues with
-- a stage. Few issues have one, but finding them read the whole table.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_staged_open
    ON issue (parent_issue_id)
    WHERE parent_issue_id IS NOT NULL AND stage IS NOT NULL AND status NOT IN ('done', 'cancelled');
