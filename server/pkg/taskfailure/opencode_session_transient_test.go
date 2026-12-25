package taskfailure

import (
	"strings"
	"testing"
)

const openCodeProviderOutage = `opencode session/prompt failed: session/prompt: Internal error: Service temporarily unavailable (code=-32603, data={"service":"session","errorName":"provider.internal"})`
const openCodeStatementFailure = `opencode session/prompt failed: session/prompt: Internal error: Failed to execute statement (code=-32603, data={"service":"session","errorName":"unknown"})`

func TestOpenCodeSessionTransientFailureRetries(t *testing.T) {
	for _, raw := range []string{openCodeProviderOutage, openCodeStatementFailure} {
		t.Run(raw, func(t *testing.T) {
			if got := Classify(raw); got != ReasonAgentProviderNetwork {
				t.Fatalf("Classify = %q, want %q", got, ReasonAgentProviderNetwork)
			}
			for _, oldReason := range []string{
				ReasonAgentProviderServerError.String(), ReasonAgentUnknown.String(), "agent_error",
			} {
				if got := NormalizeDaemonReason(oldReason, raw); got != ReasonAgentProviderNetwork {
					t.Fatalf("NormalizeDaemonReason(%q) = %q, want %q", oldReason, got, ReasonAgentProviderNetwork)
				}
			}
		})
	}
}

func TestOpenCodeSessionTransientFailureStaysSpecific(t *testing.T) {
	for _, tc := range []struct {
		name       string
		raw        string
		want       Reason
		normalized Reason
	}{
		{"quoted tool output is not a prompt failure", "tool output: " + openCodeStatementFailure, ReasonAgentProviderServerError, ReasonAgentProviderServerError},
		{"other providers stay server errors", strings.Replace(openCodeProviderOutage, "opencode", "kiro", 1), ReasonAgentProviderServerError, ReasonAgentProviderServerError},
		{"other internal errors stay server errors", strings.Replace(openCodeProviderOutage, "Service temporarily unavailable", "Invalid request", 1), ReasonAgentProviderServerError, ReasonAgentProviderServerError},
		{"authentication still wins", openCodeProviderOutage + "; invalid API key", ReasonAgentProviderAuthOrAccess, ReasonAgentProviderServerError},
		{"capacity still wins", openCodeProviderOutage + "; HTTP 429", ReasonAgentProviderCapacityOrRateLimit, ReasonAgentProviderServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.raw); got != tc.want {
				t.Fatalf("Classify = %q, want %q", got, tc.want)
			}
			normalized := tc.normalized
			if normalized == "" {
				normalized = tc.want
			}
			if got := NormalizeDaemonReason(ReasonAgentProviderServerError.String(), tc.raw); got != normalized {
				t.Fatalf("NormalizeDaemonReason = %q, want %q", got, normalized)
			}
		})
	}
}
