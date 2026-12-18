package service

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// RuntimeSelector describes capability-based runtime pool targeting for an
// agent that is not pinned to a single agent_runtime row.
type RuntimeSelector struct {
	Provider      string   `json:"provider"`
	Requires      []string `json:"requires,omitempty"`
	PriorityOrder []string `json:"priority_order,omitempty"`
}

// NormalizeRuntimeSelector validates and normalizes a RuntimeSelector so
// database JSONB containment queries and Go-side delivery checks match
// identically.
func NormalizeRuntimeSelector(sel RuntimeSelector) (RuntimeSelector, error) {
	provider := strings.ToLower(strings.TrimSpace(sel.Provider))
	if provider == "" {
		return RuntimeSelector{}, fmt.Errorf("runtime_selector.provider is required")
	}
	requires := normalizeCapabilityTags(sel.Requires, true)
	priorityOrder := normalizeCapabilityTags(sel.PriorityOrder, false)
	return RuntimeSelector{
		Provider:      provider,
		Requires:      requires,
		PriorityOrder: priorityOrder,
	}, nil
}

// ParseRuntimeSelector decodes a persisted agent.runtime_selector JSONB payload.
func ParseRuntimeSelector(raw []byte) (RuntimeSelector, bool) {
	if len(raw) == 0 {
		return RuntimeSelector{}, false
	}
	var sel RuntimeSelector
	if err := json.Unmarshal(raw, &sel); err != nil {
		return RuntimeSelector{}, false
	}
	norm, err := NormalizeRuntimeSelector(sel)
	if err != nil {
		return RuntimeSelector{}, false
	}
	return norm, true
}

// HasRuntimeSelector reports whether raw encodes a valid runtime_selector.
func HasRuntimeSelector(raw []byte) bool {
	_, ok := ParseRuntimeSelector(raw)
	return ok
}

// AgentHasRuntime reports whether an agent has either a pinned runtime_id or a
// valid capability-pool runtime_selector.
func AgentHasRuntime(agent db.Agent) bool {
	return agent.RuntimeID.Valid || HasRuntimeSelector(agent.RuntimeSelector)
}

// NormalizeRuntimeCapabilities trims, lowercases, deduplicates, and sorts a
// runtime's capability tag list.
func NormalizeRuntimeCapabilities(caps []string) []string {
	return normalizeCapabilityTags(caps, true)
}

// ParseRuntimeCapabilities decodes a persisted agent_runtime.capabilities JSONB array.
func ParseRuntimeCapabilities(raw []byte) []string {
	if len(raw) == 0 {
		return []string{}
	}
	var caps []string
	if err := json.Unmarshal(raw, &caps); err != nil {
		return []string{}
	}
	return normalizeCapabilityTags(caps, true)
}

// RuntimeAdmittingHeadroom reports whether a runtime's persisted headroom
// snapshot allows admitting new work. Empty or unparseable headroom defaults to
// true so legacy daemons remain fully eligible.
func RuntimeAdmittingHeadroom(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	var probe struct {
		Admitting *bool `json:"admitting"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil || probe.Admitting == nil {
		return true
	}
	return *probe.Admitting
}

// ParseRuntimeHeadroom decodes a persisted agent_runtime.headroom JSONB object.
// Returns nil when the column is empty or `{}` (no headroom reported yet).
func ParseRuntimeHeadroom(raw []byte) *protocol.RuntimeHeadroom {
	if len(raw) == 0 {
		return nil
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || len(rawMap) == 0 {
		return nil
	}
	var hr protocol.RuntimeHeadroom
	if err := json.Unmarshal(raw, &hr); err != nil {
		return nil
	}
	return &hr
}

// RuntimeMatchesSelector reports whether rt satisfies the provider, capability,
// and headroom requirements encoded in rawSelector.
func RuntimeMatchesSelector(rt db.AgentRuntime, rawSelector []byte) bool {
	sel, ok := ParseRuntimeSelector(rawSelector)
	if !ok {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(rt.Provider), sel.Provider) {
		return false
	}
	if !RuntimeAdmittingHeadroom(rt.Headroom) {
		return false
	}
	if len(sel.Requires) == 0 {
		return true
	}
	caps := ParseRuntimeCapabilities(rt.Capabilities)
	have := make(map[string]struct{}, len(caps))
	for _, c := range caps {
		have[c] = struct{}{}
	}
	for _, req := range sel.Requires {
		if _, exists := have[req]; !exists {
			return false
		}
	}
	return true
}

// AgentPermitsClaimRuntime checks whether rt is authorized to execute a task
// belonging to agent: pinned agents must match agent.RuntimeID exactly; pooled
// agents must match workspace, provider, required capabilities, and headroom.
func AgentPermitsClaimRuntime(agent db.Agent, rt db.AgentRuntime) bool {
	if agent.RuntimeID.Valid {
		return agent.RuntimeID == rt.ID
	}
	if agent.WorkspaceID != rt.WorkspaceID {
		return false
	}
	return RuntimeMatchesSelector(rt, agent.RuntimeSelector)
}

func normalizeCapabilityTags(in []string, sorted bool) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		tag := strings.ToLower(strings.TrimSpace(raw))
		if tag == "" {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	if sorted {
		sort.Strings(out)
	}
	return out
}
