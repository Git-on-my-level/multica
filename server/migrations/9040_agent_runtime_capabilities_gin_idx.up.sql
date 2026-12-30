-- Concurrent GIN index for agent_runtime capabilities (split from 9037 to
-- satisfy the CONCURRENTLY single-statement migration lint rule; idempotent on
-- hosts where 9037 already ran).
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_runtime_capabilities_gin
    ON agent_runtime USING GIN (capabilities);
