package handler

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/jackc/pgx/v5"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	signedBodySourceGitHubApp = "github_app"
	signedBodySourceVCS       = "vcs"
	signedBodyScopeGlobal     = "global"
)

// claimSignedWebhookBody reports whether this is the first time a webhook body
// is seen in its scope, and records it. Call it only after the signature was
// verified, or an unsigned request could block a real delivery. Headers are not
// signed, so neither the delivery id nor the event name can be part of the key.
func (h *Handler) claimSignedWebhookBody(ctx context.Context, source, scopeID string, body []byte) (bool, error) {
	sum := sha256.Sum256(body)
	_, err := h.Queries.RecordWebhookSignedBody(ctx, db.RecordWebhookSignedBodyParams{
		Source: source, ScopeID: scopeID, BodySha256: sum[:],
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
