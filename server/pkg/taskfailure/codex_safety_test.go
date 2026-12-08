package taskfailure

import (
	"strings"
	"testing"
)

func TestIsCodexSafetyRefusal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		provider string
		raw      string
		want     bool
	}{
		{name: "original diagnostic", provider: "codex", raw: CodexSafetyRefusalDiagnostic, want: true},
		{name: "flagged content diagnostic", provider: "codex", raw: CodexSafetyRefusalFlaggedDiagnostic, want: true},
		{name: "case and surrounding whitespace", provider: "codex", raw: " \n" + strings.ToUpper(CodexSafetyRefusalFlaggedDiagnostic) + "\t", want: true},
		{name: "ascii apostrophe variant", provider: "codex", raw: strings.ReplaceAll(CodexSafetyRefusalFlaggedDiagnostic, "’", "'"), want: true},
		{name: "other provider", provider: "claude", raw: CodexSafetyRefusalFlaggedDiagnostic, want: false},
		{name: "quoted diagnostic", provider: "codex", raw: "tool output: " + CodexSafetyRefusalFlaggedDiagnostic, want: false},
		{name: "additional output", provider: "codex", raw: CodexSafetyRefusalFlaggedDiagnostic + "\nexit status 1", want: false},
		{name: "unrelated error", provider: "codex", raw: "API Error: 503 service unavailable", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCodexSafetyRefusal(tc.provider, tc.raw); got != tc.want {
				t.Fatalf("IsCodexSafetyRefusal(%q, %q) = %v, want %v", tc.provider, tc.raw, got, tc.want)
			}
		})
	}
}

func TestNormalizeDaemonReasonUpgradesCodexSafetyRefusal(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{
		ReasonAgentUnknown.String(),
		ReasonAgentProcessFailure.String(),
		"agent_error",
		ReasonCodexSafetyRefusal.String(),
	} {
		if got := NormalizeDaemonReason(reason, CodexSafetyRefusalFlaggedDiagnostic); got != ReasonCodexSafetyRefusal {
			t.Errorf("NormalizeDaemonReason(%q) = %q, want %q", reason, got, ReasonCodexSafetyRefusal)
		}
	}
	if got := NormalizeDaemonReason(ReasonAgentProviderNetwork.String(), CodexSafetyRefusalFlaggedDiagnostic); got != ReasonCodexSafetyRefusal {
		t.Errorf("transport-tagged legacy refusal was not reclassified: %q", got)
	}
	if got := NormalizeDaemonReason(ReasonRuntimeOffline.String(), CodexSafetyRefusalFlaggedDiagnostic); got != ReasonRuntimeOffline {
		t.Errorf("platform failure was overwritten by provider diagnostic: %q", got)
	}
}
