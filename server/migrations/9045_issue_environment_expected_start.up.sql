-- The start command the member was shown when queueing a start. The daemon
-- refuses to run anything else. NULL for other actions.
ALTER TABLE issue_environment_command
    ADD COLUMN IF NOT EXISTS expected_start text;
