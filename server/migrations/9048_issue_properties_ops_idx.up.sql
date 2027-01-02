-- idx_issue_properties_gin is jsonb_path_ops, which serves only containment.
-- The default operator class also answers key existence (properties ? key),
-- so "which issues carry this property" can be read from an index.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_issue_properties_ops
    ON issue USING gin (properties jsonb_ops);
