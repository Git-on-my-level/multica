-- Why the platform created an automatic retry: the failure_reason of the
-- attempt it replaces. 'queued_expired' sticks to every later attempt of the
-- chain, because a task that expired in the queue gets exactly one automatic
-- retry whatever ends that retry. NULL on rows that are not automatic retries
-- and on retries created before this column existed.
--
-- Additive, nullable and without a default, so no row is rewritten and a server
-- from before this migration keeps reading and writing the table.
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';

ALTER TABLE agent_task_queue ADD COLUMN IF NOT EXISTS auto_retry_reason text;
