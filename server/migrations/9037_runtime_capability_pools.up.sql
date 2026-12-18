-- Migration 9037: capability-matched runtime pools and runtime headroom.
--
-- Extends agent_runtime with declared/auto-detected capability tags and
-- daemon-reported headroom snapshots, and adds an optional runtime_selector
-- JSONB to agent so an agent can target a capability pool instead of pinning
-- to a single agent_runtime row.
--
-- Note on agent.runtime_id: migration 251 (MUL-5559) already made
-- agent.runtime_id nullable so deleting a runtime unbinds pinned agents
-- without destroying them. Keeping agent.runtime_id nullable without a
-- table-level (runtime_id IS NOT NULL OR runtime_selector IS NOT NULL) CHECK
-- preserves runtime-unbind semantics; the API enforces that newly created
-- agents specify either runtime_id or runtime_selector.
--
-- Note on agent_task_queue.runtime_id: migration 251 made runtime_id nullable
-- with CHECK (runtime_id IS NOT NULL OR completed_at IS NOT NULL). Pooled
-- agents enqueue tasks with runtime_id = NULL while status IN ('queued',
-- 'deferred') and stamp runtime_id atomically at claim time
-- (status -> 'dispatched'). Relax the check to permit NULL runtime_id on
-- queued/deferred rows while still requiring a non-NULL runtime_id on every
-- dispatched/running/waiting_local_directory row.

ALTER TABLE agent_runtime
    ADD COLUMN IF NOT EXISTS capabilities JSONB NOT NULL DEFAULT '[]'::jsonb,
    ADD COLUMN IF NOT EXISTS headroom JSONB NOT NULL DEFAULT '{}'::jsonb;

ALTER TABLE agent
    ADD COLUMN IF NOT EXISTS runtime_selector JSONB;

ALTER TABLE agent_task_queue
    DROP CONSTRAINT IF EXISTS agent_task_queue_active_requires_runtime;

ALTER TABLE agent_task_queue
    ADD CONSTRAINT agent_task_queue_active_requires_runtime
    CHECK (runtime_id IS NOT NULL OR completed_at IS NOT NULL OR status IN ('queued', 'deferred'))
    NOT VALID;

CREATE INDEX IF NOT EXISTS idx_agent_task_queue_pooled_queued
    ON agent_task_queue (priority DESC, created_at ASC, id ASC)
    WHERE runtime_id IS NULL AND status = 'queued';

CREATE INDEX IF NOT EXISTS idx_agent_runtime_capabilities_gin
    ON agent_runtime USING GIN (capabilities);
