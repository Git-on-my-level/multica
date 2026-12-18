-- Reverts 9037_runtime_capability_pools.up.sql.

DROP INDEX IF EXISTS idx_agent_runtime_capabilities_gin;
DROP INDEX IF EXISTS idx_agent_task_queue_pooled_queued;

ALTER TABLE agent_task_queue
    DROP CONSTRAINT IF EXISTS agent_task_queue_active_requires_runtime;

ALTER TABLE agent_task_queue
    ADD CONSTRAINT agent_task_queue_active_requires_runtime
    CHECK (runtime_id IS NOT NULL OR completed_at IS NOT NULL)
    NOT VALID;

ALTER TABLE agent
    DROP COLUMN IF EXISTS runtime_selector;

ALTER TABLE agent_runtime
    DROP COLUMN IF EXISTS headroom,
    DROP COLUMN IF EXISTS capabilities;
