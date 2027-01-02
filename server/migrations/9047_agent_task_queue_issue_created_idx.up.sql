-- Serves one page of an issue's runs, newest first, without reading and
-- sorting every run the issue ever had.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_issue_created
    ON agent_task_queue (issue_id, created_at DESC, id DESC);
