package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestAgentToResponseExposesRuntimeSelector(t *testing.T) {
	h := &Handler{}
	pooled := db.Agent{
		ID:              util.MustParseUUID("11111111-1111-1111-1111-111111111111"),
		WorkspaceID:     util.MustParseUUID("22222222-2222-2222-2222-222222222222"),
		Name:            "pooled-worker",
		RuntimeMode:     "local",
		RuntimeSelector: []byte(`{"provider":"codex","requires":["linux","worker_vm"],"priority_order":["worker_vm","idle_mac"]}`),
	}

	resp := h.agentToResponse(pooled)
	if resp.RuntimeID != "" {
		t.Fatalf("expected empty RuntimeID for pooled agent, got %q", resp.RuntimeID)
	}
	if !resp.RuntimeBound {
		t.Fatal("expected RuntimeBound=true for pooled agent with runtime_selector")
	}
	if resp.RuntimeSelector == nil || resp.RuntimeSelector.Provider != "codex" {
		t.Fatalf("unexpected RuntimeSelector: %+v", resp.RuntimeSelector)
	}
	if want := []string{"linux", "worker_vm"}; !reflect.DeepEqual(resp.RuntimeSelector.Requires, want) {
		t.Fatalf("requires = %v, want %v", resp.RuntimeSelector.Requires, want)
	}
	if want := []string{"worker_vm", "idle_mac"}; !reflect.DeepEqual(resp.RuntimeSelector.PriorityOrder, want) {
		t.Fatalf("priority_order = %v, want %v", resp.RuntimeSelector.PriorityOrder, want)
	}

	unbound := db.Agent{
		ID:          util.MustParseUUID("33333333-3333-3333-3333-333333333333"),
		WorkspaceID: util.MustParseUUID("22222222-2222-2222-2222-222222222222"),
		Name:        "unbound-agent",
	}
	unboundResp := h.agentToResponse(unbound)
	if unboundResp.RuntimeBound || unboundResp.RuntimeSelector != nil {
		t.Fatalf("expected unbound agent to have RuntimeBound=false and nil selector, got %+v", unboundResp)
	}
}

func TestRuntimeToResponseExposesCapabilitiesAndHeadroom(t *testing.T) {
	rt := db.AgentRuntime{
		ID:           util.MustParseUUID("11111111-1111-1111-1111-111111111111"),
		WorkspaceID:  util.MustParseUUID("22222222-2222-2222-2222-222222222222"),
		Provider:     "codex",
		Capabilities: []byte(`["macos","arm64","codex","xcode"]`),
		Headroom:     []byte(`{"cpu_pct":31.5,"ram_pct":62.0,"max_cpu_pct":80,"max_ram_pct":85,"admitting":true}`),
	}

	resp := runtimeToResponse(rt)
	if want := []string{"arm64", "codex", "macos", "xcode"}; !reflect.DeepEqual(resp.Capabilities, want) {
		t.Fatalf("capabilities = %v, want %v", resp.Capabilities, want)
	}
	if resp.Headroom == nil || !resp.Headroom.Admitting || resp.Headroom.CPUPct != 31.5 || resp.Headroom.RAMPct != 62.0 {
		t.Fatalf("unexpected headroom: %+v", resp.Headroom)
	}
}

func TestCreateAgentValidationRuntimeIDOrSelector(t *testing.T) {
	h := &Handler{}
	newAuthedReq := func(payload map[string]any) *http.Request {
		b, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/agents", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-ID", "11111111-1111-1111-1111-111111111111")
		req.Header.Set("X-Workspace-ID", "22222222-2222-2222-2222-222222222222")
		return req
	}

	tests := []struct {
		name    string
		payload map[string]any
		wantSub string
	}{
		{
			name:    "missing both runtime_id and runtime_selector",
			payload: map[string]any{"name": "no-runtime"},
			wantSub: "runtime_id or runtime_selector is required",
		},
		{
			name: "both runtime_id and runtime_selector set",
			payload: map[string]any{
				"name":             "both",
				"runtime_id":       "33333333-3333-3333-3333-333333333333",
				"runtime_selector": map[string]any{"provider": "codex"},
			},
			wantSub: "not both",
		},
		{
			name: "runtime_selector missing provider",
			payload: map[string]any{
				"name":             "bad-selector",
				"runtime_selector": map[string]any{"requires": []string{"linux"}},
			},
			wantSub: "runtime_selector.provider is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.CreateAgent(w, newAuthedReq(tc.payload))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", w.Code, w.Body.String())
			}
			if !bytes.Contains(w.Body.Bytes(), []byte(tc.wantSub)) {
				t.Fatalf("body %q does not contain %q", w.Body.String(), tc.wantSub)
			}
		})
	}
}
