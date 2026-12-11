CREATE FUNCTION require_issue_typed_wait() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    -- Only entering blocked or waiting needs a typed condition. A reassignment
    -- or project move inside the column is not an entry; 9034 disarms the old
    -- owner's rule and the new owner may register its own.
    IF TG_OP = 'UPDATE' AND NEW.status = OLD.status THEN
        RETURN NULL;
    END IF;
    -- A server-side refusal (merge-return custody) parks the issue in blocked
    -- for its human owner inside its own transaction; it names no condition.
    IF current_setting('multica.typed_wait_exempt', true) = 'merge_return_refusal' THEN
        RETURN NULL;
    END IF;
    -- Adding the workspace's Waiting status enables the entry policy.
    IF NOT EXISTS (
        SELECT 1 FROM issue_status
        WHERE workspace_id=NEW.workspace_id AND key='waiting' AND archived_at IS NULL
    ) THEN
        RETURN NULL;
    END IF;

    -- Read the committed candidate after the status writer has registered
    -- its wakeup. A second transition out in the same transaction supersedes
    -- the earlier entry.
    IF EXISTS (
        SELECT 1 FROM issue i
        WHERE i.id=NEW.id AND i.status=NEW.status AND NOT EXISTS (
            SELECT 1 FROM issue_wakeup w
            WHERE w.issue_id=i.id AND w.id::text=i.metadata->>'typed_wait_wakeup_id'
              AND w.agent_id=i.assignee_id AND w.enabled
              AND i.metadata->>'typed_wait_condition' IS NOT NULL
        )
    ) THEN
        RAISE check_violation USING CONSTRAINT = 'issue_typed_wait_required',
            MESSAGE = 'entering blocked or waiting requires a typed wait condition';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER issue_typed_wait_required
AFTER INSERT OR UPDATE OF status, assignee_id, assignee_type, project_id ON issue
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (NEW.status IN ('blocked', 'waiting'))
EXECUTE FUNCTION require_issue_typed_wait();
