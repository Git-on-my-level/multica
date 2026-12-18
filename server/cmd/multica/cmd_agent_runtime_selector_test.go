package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func newAgentCreateSelectorTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "create"}
	cmd.Flags().String("name", "", "")
	cmd.Flags().String("description", "", "")
	cmd.Flags().String("instructions", "", "")
	cmd.Flags().String("conversation-starters", "", "")
	cmd.Flags().String("runtime-id", "", "")
	cmd.Flags().String("runtime-selector", "", "")
	cmd.Flags().String("runtime-config", "", "")
	cmd.Flags().String("model", "", "")
	cmd.Flags().String("thinking-level", "", "")
	cmd.Flags().String("service-tier", "", "")
	cmd.Flags().String("custom-args", "", "")
	cmd.Flags().String("custom-env", "", "")
	cmd.Flags().Bool("custom-env-stdin", false, "")
	cmd.Flags().String("custom-env-file", "", "")
	cmd.Flags().String("mcp-config", "", "")
	cmd.Flags().Bool("mcp-config-stdin", false, "")
	cmd.Flags().String("mcp-config-file", "", "")
	cmd.Flags().String("visibility", "private", "")
	cmd.Flags().String("permission-mode", "", "")
	cmd.Flags().Bool("public-to-workspace", false, "")
	cmd.Flags().StringSlice("public-to-member", nil, "")
	cmd.Flags().Int32("max-concurrent-tasks", 6, "")
	cmd.Flags().String("output", "json", "")
	cmd.Flags().String("profile", "", "")
	return cmd
}

func newAgentUpdateSelectorTestCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "update"}
	cmd.Flags().String("name", "", "")
	cmd.Flags().String("description", "", "")
	cmd.Flags().String("instructions", "", "")
	cmd.Flags().String("conversation-starters", "", "")
	cmd.Flags().String("runtime-id", "", "")
	cmd.Flags().String("runtime-selector", "", "")
	cmd.Flags().String("runtime-config", "", "")
	cmd.Flags().String("model", "", "")
	cmd.Flags().String("thinking-level", "", "")
	cmd.Flags().String("service-tier", "", "")
	cmd.Flags().String("custom-args", "", "")
	cmd.Flags().String("mcp-config", "", "")
	cmd.Flags().Bool("mcp-config-stdin", false, "")
	cmd.Flags().String("mcp-config-file", "", "")
	cmd.Flags().String("visibility", "", "")
	cmd.Flags().String("permission-mode", "", "")
	cmd.Flags().Bool("public-to-workspace", false, "")
	cmd.Flags().StringSlice("public-to-member", nil, "")
	cmd.Flags().String("status", "", "")
	cmd.Flags().Int32("max-concurrent-tasks", 0, "")
	cmd.Flags().String("output", "json", "")
	cmd.Flags().String("profile", "", "")
	return cmd
}

func TestRunAgentCreateWithRuntimeSelector(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/agents" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":               "agent-pool-1",
			"name":             "pooled-codex",
			"runtime_bound":    true,
			"runtime_selector": gotBody["runtime_selector"],
		})
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	cmd := newAgentCreateSelectorTestCmd()
	_ = cmd.Flags().Set("name", "pooled-codex")
	_ = cmd.Flags().Set("runtime-selector", `{"provider":"codex","requires":["linux","worker_vm"],"priority_order":["worker_vm","idle_mac"]}`)

	out, err := captureStdout(t, func() error { return runAgentCreate(cmd, nil) })
	if err != nil {
		t.Fatalf("runAgentCreate: %v", err)
	}
	if _, hasRuntimeID := gotBody["runtime_id"]; hasRuntimeID {
		t.Fatalf("expected runtime_id to be omitted for pooled create, got %+v", gotBody)
	}
	sel, ok := gotBody["runtime_selector"].(map[string]any)
	if !ok || sel["provider"] != "codex" {
		t.Fatalf("unexpected runtime_selector payload: %+v", gotBody["runtime_selector"])
	}
	if !strings.Contains(out, `"agent-pool-1"`) {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestRunAgentCreateRuntimeSelectorValidation(t *testing.T) {
	t.Chdir(t.TempDir())
	setCLITestServerEnv(t, "http://127.0.0.1:1")

	// Neither runtime-id nor runtime-selector.
	cmd := newAgentCreateSelectorTestCmd()
	_ = cmd.Flags().Set("name", "a")
	if err := runAgentCreate(cmd, nil); err == nil || !strings.Contains(err.Error(), "--runtime-id or --runtime-selector") {
		t.Fatalf("expected missing runtime error, got %v", err)
	}

	// Both runtime-id and runtime-selector.
	cmdBoth := newAgentCreateSelectorTestCmd()
	_ = cmdBoth.Flags().Set("name", "a")
	_ = cmdBoth.Flags().Set("runtime-id", "rt-1")
	_ = cmdBoth.Flags().Set("runtime-selector", `{"provider":"codex"}`)
	if err := runAgentCreate(cmdBoth, nil); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected mutual exclusion error, got %v", err)
	}

	// Malformed JSON.
	cmdBad := newAgentCreateSelectorTestCmd()
	_ = cmdBad.Flags().Set("name", "a")
	_ = cmdBad.Flags().Set("runtime-selector", `{bad`)
	if err := runAgentCreate(cmdBad, nil); err == nil || !strings.Contains(err.Error(), "valid JSON object") {
		t.Fatalf("expected JSON parse error, got %v", err)
	}
}

func TestRunAgentUpdateWithRuntimeSelector(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("MULTICA_AGENT_ID", "")
	t.Setenv("MULTICA_TASK_ID", "")

	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/agents/agent-1" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "agent-1", "name": "pooled"})
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)

	cmd := newAgentUpdateSelectorTestCmd()
	_ = cmd.Flags().Set("runtime-selector", `{"provider":"claude","requires":["macos","xcode"]}`)
	if _, err := captureStdout(t, func() error { return runAgentUpdate(cmd, []string{"agent-1"}) }); err != nil {
		t.Fatalf("runAgentUpdate: %v", err)
	}
	sel, ok := gotBody["runtime_selector"].(map[string]any)
	if !ok || sel["provider"] != "claude" {
		t.Fatalf("unexpected runtime_selector payload: %+v", gotBody)
	}
}
