-- Drop the legacy workspace foreign key from anx_issue_outcome on existing
-- databases that applied 9035 before the no-foreign-key policy (MUL-11569).
-- Workspace deletion cleans up anx_issue_outcome in workspace_delete.sql.
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';

ALTER TABLE anx_issue_outcome DROP CONSTRAINT IF EXISTS anx_issue_outcome_workspace_id_fkey;
