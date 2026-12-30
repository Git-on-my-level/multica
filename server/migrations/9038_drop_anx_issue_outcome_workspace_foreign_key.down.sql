-- No-op down migration: the no-foreign-key rule forbids re-adding the
-- constraint, and workspace_delete.sql owns cleanup of anx_issue_outcome.
SELECT 1;
