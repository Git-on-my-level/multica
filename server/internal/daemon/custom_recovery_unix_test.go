//go:build unix

package daemon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

func TestRunTaskCustomOpenCodeRecovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		responseID string
		wantStatus string
		wantPrompt bool
	}{
		{name: "confirmed original session reaches owner prompt", responseID: "ses-original", wantStatus: "completed", wantPrompt: true},
		{name: "OpenCode 2.x load without an echoed ID reaches owner prompt", wantStatus: "completed", wantPrompt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirectTestHome(t, t.TempDir())
			t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
			t.Setenv("MULTICA_OPENCODE_TRANSPORT", "")
			root := t.TempDir()
			bin := filepath.Join(root, "custom-opencode")
			requests := filepath.Join(root, "requests")
			promptMarker := filepath.Join(root, "prompt-delivered")
			writeTestExecutable(t, bin, []byte(`#!/bin/sh
if [ "$1" = "export" ] || [ "$1" = "session" ]; then
  printf 'usage unavailable\n' >&2
  exit 1
fi
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$CUSTOM_REQUESTS"
  id=$(printf '%s' "$line" | sed -n 's/^{"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}\n' "$id" ;;
    *'"method":"session/load"'*)
      if [ "$CUSTOM_RESPONSE_ID" = "" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"%s"}}\n' "$id" "$CUSTOM_RESPONSE_ID"
      fi ;;
    *'"method":"session/prompt"'*)
      touch "$CUSTOM_PROMPT_MARKER"
      printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ses-original","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"continued"}}}}'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1}}}\n' "$id" ;;
  esac
done
`))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			d := &Daemon{
				client: NewClient(server.URL), logger: logger,
				workspaces: make(map[string]*workspaceState), activeEnvRoots: make(map[string]int),
				runtimeIndex: map[string]Runtime{
					"rt-custom": {ID: "rt-custom", Provider: "opencode", ProfileID: "profile-custom"},
				},
				profileLaunchSpecs: map[string]profileLaunchSpec{
					"profile-custom": {path: bin},
				},
				cfg: Config{WorkspacesRoot: t.TempDir(), AgentTimeout: 10 * time.Second, ServerBaseURL: server.URL},
			}
			task := Task{
				ID: "custom-retry", WorkspaceID: "custom-workspace", RuntimeID: "rt-custom", IssueID: "custom-issue",
				AgentID: "custom-agent", AuthToken: "mat_custom_fixture",
				PriorSessionID: "ses-original", RequireSameSession: true,
				Agent: &AgentData{ID: "custom-agent", Name: "custom-agent", CustomEnv: map[string]string{
					"CUSTOM_REQUESTS": requests, "CUSTOM_RESPONSE_ID": tc.responseID, "CUSTOM_PROMPT_MARKER": promptMarker,
				}},
			}
			prior, err := execenv.Prepare(execenv.PrepareParams{
				WorkspacesRoot: d.cfg.WorkspacesRoot, WorkspaceID: task.WorkspaceID,
				TaskID: "custom-parent", Provider: "opencode",
				Task: execenv.TaskContextForEnv{AgentID: task.AgentID, IssueID: task.IssueID},
			}, logger)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = prior.Cleanup(true) })
			prior.ReleaseLock()
			task.PriorWorkDir = prior.WorkDir

			result, err := d.runTask(context.Background(), task, "opencode", 0, logger)
			if err != nil {
				t.Fatalf("runTask: %v", err)
			}
			if result.Status != tc.wantStatus {
				t.Fatalf("result = %+v, want status %q", result, tc.wantStatus)
			}
			_, promptErr := os.Stat(promptMarker)
			if tc.wantPrompt && promptErr != nil {
				t.Fatalf("owner prompt was not delivered: %v", promptErr)
			}
			if !tc.wantPrompt {
				if !os.IsNotExist(promptErr) {
					t.Fatalf("unverifiable recovery delivered owner prompt: %v", promptErr)
				}
				if !strings.Contains(result.Comment, "automatic recovery cannot verify same-session resume with a custom runtime command") {
					t.Fatalf("failure lost its original class: %+v", result)
				}
			}
			recorded, readErr := os.ReadFile(requests)
			if readErr != nil {
				t.Fatal(readErr)
			}
			raw := string(recorded)
			if strings.Count(raw, `"method":"session/load"`) != 1 || !strings.Contains(raw, `"sessionId":"ses-original"`) {
				t.Fatalf("recovery did not bind the original session exactly once:\n%s", raw)
			}
			if strings.Contains(raw, `"method":"session/new"`) {
				t.Fatalf("recovery created a replacement session:\n%s", raw)
			}
			if tc.wantPrompt && result.SessionID != "ses-original" {
				t.Fatalf("result session = %q, want original", result.SessionID)
			}
		})
	}
}
