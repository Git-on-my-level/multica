-- When a pull request's head last moved to another commit. The no-progress run
-- cap reads it: a push to a linked pull request is progress on a blocked issue.
-- updated_at cannot answer this, because every webhook and snapshot moves it.
--
-- NULL means no push has been seen since this migration. Learning the head of a
-- row that had none is not a push. The trigger writes only the row being
-- updated, so it takes no lock the writer does not already hold.
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';

ALTER TABLE github_pull_request ADD COLUMN IF NOT EXISTS head_changed_at timestamptz;
ALTER TABLE vcs_pull_request ADD COLUMN IF NOT EXISTS head_changed_at timestamptz;

CREATE OR REPLACE FUNCTION set_pull_request_head_changed_at() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 NEW.head_changed_at := clock_timestamp();
 RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS github_pull_request_head_changed_at ON github_pull_request;
CREATE TRIGGER github_pull_request_head_changed_at BEFORE UPDATE OF head_sha ON github_pull_request FOR EACH ROW
 WHEN (OLD.head_sha <> '' AND NEW.head_sha <> '' AND OLD.head_sha <> NEW.head_sha)
 EXECUTE FUNCTION set_pull_request_head_changed_at();

DROP TRIGGER IF EXISTS vcs_pull_request_head_changed_at ON vcs_pull_request;
CREATE TRIGGER vcs_pull_request_head_changed_at BEFORE UPDATE OF head_sha ON vcs_pull_request FOR EACH ROW
 WHEN (OLD.head_sha <> '' AND NEW.head_sha <> '' AND OLD.head_sha <> NEW.head_sha)
 EXECUTE FUNCTION set_pull_request_head_changed_at();
