//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunTaskSameSessionRecoveryRequeuesBeforeLaunch(t *testing.T) {
	for _, tc := range []struct {
		name         string
		requeue      bool
		conflict     bool
		wantRequeued bool
	}{
		{name: "first unavailable session stays retryable", requeue: true, wantRequeued: true},
		{name: "second unavailable session fails with bounded reason"},
		{name: "stale rediscovery claim is discarded", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			redirectTestHome(t, t.TempDir())
			t.Setenv("MULTICA_TASK_CONFIG_ROOT", "")
			root := t.TempDir()
			attempts := filepath.Join(root, "attempts")
			fakeCodex := filepath.Join(root, "codex")
			writeTestExecutable(t, fakeCodex, []byte(`#!/bin/sh
case "$1" in
  --version|-v) printf '0.144.6\n'; exit 0 ;;
esac
printf '%s\n' "$*" >> "$CODEX_ATTEMPTS"
`))
			requeueCalls, startCalls := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/requeue-same-session-recovery"):
					requeueCalls++
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["runtime_id"] != "rt-codex" || body["dispatched_at"] == "" {
						t.Errorf("invalid rediscovery request: %+v, %v", body, err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.conflict {
						w.WriteHeader(http.StatusConflict)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]bool{"requeued": tc.requeue})
				case strings.HasSuffix(r.URL.Path, "/start"):
					startCalls++
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer server.Close()
			logger := slog.Default()
			d := &Daemon{
				client: NewClient(server.URL), logger: logger,
				workspaces: make(map[string]*workspaceState), activeEnvRoots: make(map[string]int),
				runtimeIndex: map[string]Runtime{"rt-codex": {ID: "rt-codex", Provider: "codex"}},
				activeStores: make(map[string]int),
				cfg: Config{WorkspacesRoot: t.TempDir(), AgentTimeout: 10 * time.Second, ServerBaseURL: server.URL,
					Agents: map[string]AgentEntry{"codex": {Path: fakeCodex}}},
			}
			task := Task{
				ID: "codex-recovery", WorkspaceID: "codex-workspace", RuntimeID: "rt-codex", IssueID: "codex-issue",
				AgentID: "codex-agent", AuthToken: "mat_codex_fixture", StartClaimSupported: true,
				DispatchedAt:   time.Now().UTC().Format(time.RFC3339Nano),
				PriorSessionID: "original-session", PriorWorkDir: filepath.Join(root, "missing"), RequireSameSession: true,
				Agent: &AgentData{ID: "codex-agent", Name: "codex-agent", CustomEnv: map[string]string{"CODEX_ATTEMPTS": attempts}},
			}

			_, err := d.runTask(context.Background(), task, "codex", 0, logger)
			if tc.wantRequeued && !errors.Is(err, errSameSessionRecoveryRequeued) {
				t.Fatalf("first loss error = %v, want requeue sentinel", err)
			}
			if tc.conflict && !errors.Is(err, errStartClaimRejected) {
				t.Fatalf("stale rediscovery error = %v, want start-claim rejection", err)
			}
			if !tc.wantRequeued && !tc.conflict && (err == nil || !strings.Contains(err.Error(), "after one session-discovery retry") || strings.Contains(err.Error(), "cannot reach the original session")) {
				t.Fatalf("second loss error = %v, want bounded terminal reason", err)
			}
			if requeueCalls != 1 || startCalls != 0 {
				t.Fatalf("requeue calls = %d, start calls = %d; want 1 and 0", requeueCalls, startCalls)
			}
			if recorded, readErr := os.ReadFile(attempts); !errors.Is(readErr, os.ErrNotExist) {
				t.Fatalf("provider launched during session loss: %q, read error %v", recorded, readErr)
			}
		})
	}
}
