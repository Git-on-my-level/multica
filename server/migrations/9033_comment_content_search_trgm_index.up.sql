-- Fork-only (Git-on-my-level/multica): trigram index for SearchIssues' comment
-- prefilter.
--
-- Upstream retired the global comment-content GINs (migrations 454/455)
-- because the old query reached them through correlated or hashed subplans
-- (MUL-4059). SearchIssues now scans comments once per workspace, and that
-- scan carries an indexable LOWER(c.content) LIKE prefilter outside its
-- projection fence. On multica-01 (one workspace, 165k comments, 191 MB) a
-- selective search took 0.6-0.9 s unindexed once the prefilter removed the
-- 160 MB on-disk sort, and 2-5 s before it, which put concurrent searches
-- over the 8 s statement timeout.
-- With this index, selective queries such as a PR reference read only their
-- matching rows; common tokens still choose the workspace scan because
-- search plans always use the real pattern (plan_cache_mode).
--
-- New name, so the retired idx_comment_content_trgm and its rollback path in
-- migration 455 stay untouched. Single statement: CREATE INDEX CONCURRENTLY
-- cannot run inside a transaction. pg_trgm comes from migration 137.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_comment_content_search_trgm
    ON comment USING gin (LOWER(content) gin_trgm_ops);
