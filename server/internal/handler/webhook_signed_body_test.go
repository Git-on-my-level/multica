package handler

import (
	"crypto/sha256"
	"testing"

	"github.com/google/uuid"
)

// forgetSignedBodies drops the rows a test's webhooks left, so it can run again
// on the same database.
func forgetSignedBody(t *testing.T, body []byte) {
	t.Helper()
	sum := sha256.Sum256(body)
	dbfx.Cleanup(t, `DELETE FROM webhook_signed_body WHERE body_sha256 = $1`, sum[:])
}

func TestClaimSignedWebhookBodyIsScoped(t *testing.T) {
	body := []byte("signed-body-" + uuid.NewString())
	forgetSignedBody(t, body)
	claim := func(source, scope string, body []byte) bool {
		t.Helper()
		fresh, err := testHandler.claimSignedWebhookBody(t.Context(), source, scope, body)
		if err != nil {
			t.Fatal(err)
		}
		return fresh
	}
	if !claim("vcs", "a", body) || claim("vcs", "a", body) {
		t.Fatal("a body must be claimed exactly once")
	}
	if !claim("vcs", "b", body) || !claim("github_app", "a", body) {
		t.Fatal("another scope or source must not share the claim")
	}
}
