-- Filter each kind of blocker by the target issue before checking whether the
-- blocker is still open, instead of reading the pairs through
-- effective_issue_blocker. A manual edge that a stage relation already covers
-- needs no exclusion here: either one answers "is there an open blocker" the
-- same way, so the result is the one 746 returns.
CREATE OR REPLACE FUNCTION issue_has_open_blockers(ws uuid, target uuid) RETURNS boolean
LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM issue_blocker b
  JOIN issue i ON i.id=b.blocker_issue_id AND i.workspace_id=ws
  WHERE b.workspace_id=ws AND b.issue_id=target
  AND i.status NOT IN ('done','cancelled')
  AND NOT EXISTS(SELECT 1 FROM issue_status s WHERE s.workspace_id=ws AND s.key=i.status AND s.category IN ('done','closed')))
 OR EXISTS(SELECT 1 FROM issue t
  JOIN issue i ON i.workspace_id=ws AND i.parent_issue_id=t.parent_issue_id AND i.stage<t.stage
  WHERE t.workspace_id=ws AND t.id=target
  AND t.parent_issue_id IS NOT NULL AND t.stage IS NOT NULL AND i.stage IS NOT NULL
  AND i.status NOT IN ('done','cancelled')
  AND NOT EXISTS(SELECT 1 FROM issue_status s WHERE s.workspace_id=ws AND s.key=i.status AND s.category IN ('done','closed')))
$$;
