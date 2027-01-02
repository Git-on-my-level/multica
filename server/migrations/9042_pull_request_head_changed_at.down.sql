DROP TRIGGER IF EXISTS vcs_pull_request_head_changed_at ON vcs_pull_request;
DROP TRIGGER IF EXISTS github_pull_request_head_changed_at ON github_pull_request;
DROP FUNCTION IF EXISTS set_pull_request_head_changed_at();
ALTER TABLE vcs_pull_request DROP COLUMN IF EXISTS head_changed_at;
ALTER TABLE github_pull_request DROP COLUMN IF EXISTS head_changed_at;
