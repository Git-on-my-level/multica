-- Signed webhook bodies the server has already handled. A GitHub, Forgejo or
-- Gitea signature covers only the body, so a captured request stays valid forever and
-- its delivery id header can be changed freely; the body is its only identity.
-- Rows are kept indefinitely: expiring one would let its body be replayed.
-- source is 'github_app' (scope_id 'global') or 'vcs' (scope_id is the
-- vcs_connection id, whose rows are removed with the connection).
CREATE TABLE IF NOT EXISTS webhook_signed_body (
    source      text        NOT NULL,
    scope_id    text        NOT NULL,
    body_sha256 bytea       NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (source, scope_id, body_sha256)
);
