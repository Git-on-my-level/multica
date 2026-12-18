-- Reverts 9037_runtime_capability_pools.up.sql.
-- Guard rollback so pooled agents or unassigned pooled tasks are never silently stranded.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM agent WHERE runtime_selector IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot rollback 9037_runtime_capability_pools: agents with runtime_selector still exist; rebind or archive them first';
    END IF;
    IF EXISTS (SELECT 1 FROM agent_task_queue WHERE runtime_id IS NULL AND completed_at IS NULL) THEN
        RAISE EXCEPTION 'cannot rollback 9037_runtime_capability_pools: non-completed tasks with runtime_id IS NULL still exist; drain or cancel them first';
    END IF;
END $$;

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
