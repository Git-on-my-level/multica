-- Concurrent index for pooled queued tasks (split from 9037 to satisfy the
-- CONCURRENTLY single-statement migration lint rule; idempotent on hosts where
-- 9037 already ran).
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_task_queue_pooled_queued
    ON agent_task_queue (priority DESC, created_at ASC, id ASC)
    WHERE runtime_id IS NULL AND status = 'queued';
