CREATE FUNCTION clear_issue_typed_wait() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    target text := OLD.metadata->>'typed_wait_wakeup_id';
BEGIN
    IF target IS NULL OR
       (NEW.status, NEW.assignee_id, NEW.assignee_type, NEW.project_id)
           IS NOT DISTINCT FROM (OLD.status, OLD.assignee_id, OLD.assignee_type, OLD.project_id) THEN
        RETURN NEW;
    END IF;

    UPDATE issue_wakeup
    SET enabled = false, disabled_at = coalesce(disabled_at, now()), next_fire_at = NULL,
        revision = revision + 1, updated_at = now()
    WHERE issue_id = OLD.id AND id::text = target;

    NEW.metadata := NEW.metadata - 'typed_wait_condition' - 'typed_wait_wakeup_id';
    RETURN NEW;
END;
$$;

CREATE TRIGGER issue_typed_wait_cleanup
BEFORE UPDATE OF status, assignee_id, assignee_type, project_id ON issue
FOR EACH ROW EXECUTE FUNCTION clear_issue_typed_wait();
