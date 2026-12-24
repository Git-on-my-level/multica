package daemon

import (
	"github.com/multica-ai/multica/server/pkg/agent"
	"testing"
)

func TestHermesGatewayDeadlineNeverRetriesFresh(t *testing.T) {
	result := agent.Result{Status: "failed", SessionID: "ses_existing", Error: `hermes session/resume failed: session/resume: Internal error (code=-32603, data={"details":"Gateway starting: deadline"})`}
	if shouldRetryWithFreshSession(result, "ses_existing", 0, "hermes") {
		t.Fatal("startup deadline discarded the existing session")
	}
	// Older daemons/backends that have no session in their result must also
	// retain the original fail-fast behavior instead of starting a fresh session.
	result.SessionID = ""
	if shouldRetryWithFreshSession(result, "ses_existing", 0, "hermes") {
		t.Fatal("missing result session caused a fresh-session retry")
	}
}

func TestHermesUnknownExecutionRetriesFreshBeforeRunningTools(t *testing.T) {
	result := agent.Result{
		Status:    "failed",
		SessionID: "ses_existing",
		Error:     `hermes could not switch to model "glm-5.4": session/set_model: Internal error (code=-32603, data={"details":"unknown_execution"})`,
	}
	if !shouldRetryWithFreshSession(result, "ses_existing", 0, "hermes") {
		t.Fatal("a durable Hermes execution fence kept the next trigger on the same blocked session")
	}
	if shouldRetryWithFreshSession(result, "ses_existing", 1, "hermes") {
		t.Fatal("a turn that already ran tools must not be replayed")
	}
	if shouldRetryWithFreshSession(result, "", 0, "hermes") {
		t.Fatal("a fresh-session setup failure has no prior session to replace")
	}
	if shouldRetryWithFreshSession(result, "ses_existing", 0, "claude") {
		t.Fatal("Hermes' durable execution-fence contract must not leak into other runtimes")
	}
}
