-- name: RecordWebhookSignedBody :one
-- Claims a signed webhook body for handling. Returns no row when the same body
-- was already claimed in this scope.
INSERT INTO webhook_signed_body (source, scope_id, body_sha256)
VALUES (@source, @scope_id, @body_sha256)
ON CONFLICT (source, scope_id, body_sha256) DO NOTHING
RETURNING created_at;
