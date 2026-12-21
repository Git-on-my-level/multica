package daemon

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Cache inputs, not decisions. Expiration, observation age and the final
// drain ramp still use the clock at each admission. A failed reload replaces
// the previous snapshot so a stale denial cannot strand a runtime.
type quotaGate struct {
	mappings map[string]string
	now      func() time.Time
	mu       sync.Mutex
	nextRead time.Time
	snapshot *quotaSnapshot
}

type quotaSnapshot struct {
	facts     accountFacts
	accounts  map[string]quotaAccount
	scoring   quotaScoring
	maxAge    time.Duration
	overrides []quotaOverride
}

type quotaScoring struct {
	BaseCeilingLong    float64 `json:"base_ceiling_long"`
	ShortWindowCeiling float64 `json:"short_window_ceiling"`
	FinalDrainHours    float64 `json:"final_drain_hours"`
	FinalDrainCeiling  float64 `json:"final_drain_ceiling"`
}

type quotaAccount struct {
	ReservePerDay float64 `json:"reserve_per_day"`
	RoutingMode   string  `json:"routing_mode"`
}

type quotaOverride struct {
	Action                    string    `json:"action"`
	Target                    string    `json:"target"`
	Ceiling                   *float64  `json:"ceiling"`
	ReservePerDay             *float64  `json:"reserve_per_day"`
	ExpiresAt                 time.Time `json:"expires_at"`
	UntilResetAt              time.Time `json:"until_reset_at"`
	UntilResetAccount         string    `json:"until_reset_account"`
	UntilResetConsumedAccount string    `json:"until_reset_consumed_account"`
	InitialResetCredits       *float64  `json:"initial_reset_credits"`
}

func newQuotaGate() *quotaGate {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MULTICA_QUOTA_GATE"))) {
	case "0", "false", "off":
		return nil
	}
	g := &quotaGate{now: time.Now, mappings: make(map[string]string)}
	for pair := range strings.SplitSeq(strings.ToLower(os.Getenv("MULTICA_RUNTIME_ACCOUNTS")), ",") {
		key, id, ok := strings.Cut(pair, "=")
		if ok && strings.TrimSpace(key) != "" {
			g.mappings[strings.TrimSpace(key)] = strings.TrimSpace(id)
		}
	}
	return g
}

var quotaAccountHint = regexp.MustCompile(`(?:^|[^a-z0-9])(claude|codex)-([0-9]+)(?:$|[^a-z0-9])`)

func (g *quotaGate) account(rt Runtime, command string) string {
	provider := strings.ToLower(rt.Provider)
	for _, key := range []string{rt.ProfileID, rt.Name, provider} {
		if id, ok := g.mappings[strings.ToLower(key)]; ok {
			return id
		}
	}
	hints := strings.ReplaceAll(strings.ToLower(command+" "+rt.Name+" "+rt.ProfileID), "_", "-")
	// Name the account a hint points at; an account the facts do not list
	// then fails open instead of borrowing the default account's quota.
	numbered := func(family string) string {
		for _, m := range quotaAccountHint.FindAllStringSubmatch(hints, -1) {
			if m[1] == family {
				return family + "-" + m[2]
			}
		}
		return ""
	}
	switch provider {
	case "claude", "claude-code":
		if id := numbered("claude"); id != "" {
			return id
		}
		return "claude-1"
	case "codex":
		if id := numbered("codex"); id != "" && id != "codex-1" {
			return id
		}
		return "codex"
	case "cursor":
		if strings.Contains(hints, "cursor-2") {
			return "cursor-2"
		}
		if strings.Contains(hints, "cursor-1") {
			return "cursor-1"
		}
	case "antigravity":
		return "antigravity"
	case "grok":
		return "xai"
	case "zcode":
		return "zai"
	}
	return ""
}

func loadQuotaSnapshot() *quotaSnapshot {
	home, _ := os.UserHomeDir()
	path := func(key, relative string) string {
		if p := strings.TrimSpace(os.Getenv(key)); p != "" {
			return p
		}
		if home == "" {
			return ""
		}
		return filepath.Join(home, relative)
	}
	facts, ok := readAccountFacts(path("MULTICA_CAPACITY_FACTS", ".local/state/capacity/facts.json"))
	if !ok {
		return nil
	}
	seen := make(map[string]bool)
	for i, a := range facts.Accounts {
		if strings.TrimSpace(a.ID) == "" || seen[a.ID] || a.ResetCreditsAvailable < 0 {
			return nil
		}
		seen[a.ID] = true
		for j, w := range a.Windows {
			if strings.TrimSpace(w.Name) == "" || w.UsedRatio == nil || *w.UsedRatio < 0 {
				return nil
			}
			// Same default as the account pool's loadFacts.
			if w.ObservedAt.IsZero() {
				facts.Accounts[i].Windows[j].ObservedAt = facts.GeneratedAt
			}
		}
	}
	var config struct {
		DefaultProfile string `json:"default_profile"`
		Profiles       map[string]struct {
			Capacity struct {
				MaxAgeSeconds int `json:"max_age_seconds"`
			} `json:"capacity"`
			Policy *struct {
				Scoring  json.RawMessage         `json:"scoring"`
				Accounts map[string]quotaAccount `json:"accounts"`
			} `json:"routing_policy"`
		} `json:"profiles"`
	}
	if !readAccountJSON(path("MULTICA_AGENTCTL_CONFIG", ".config/agentctl/config.json"), &config) {
		return nil
	}
	profile := config.Profiles[config.DefaultProfile]
	if config.DefaultProfile == "" || profile.Policy == nil {
		return nil
	}
	age := profile.Capacity.MaxAgeSeconds
	if age == 0 {
		age = 7200
	}
	if age < 0 || int64(age) > math.MaxInt64/int64(time.Second) {
		return nil
	}
	scoring := quotaScoring{BaseCeilingLong: .95, ShortWindowCeiling: .90, FinalDrainHours: 6, FinalDrainCeiling: .99}
	if raw := profile.Policy.Scoring; raw != nil && json.Unmarshal(raw, &scoring) != nil {
		return nil
	}
	if scoring.BaseCeilingLong <= 0 || scoring.BaseCeilingLong > 1 ||
		scoring.ShortWindowCeiling <= 0 || scoring.ShortWindowCeiling > 1 ||
		scoring.FinalDrainHours < 0 || scoring.FinalDrainHours > 720 ||
		scoring.FinalDrainCeiling <= 0 || scoring.FinalDrainCeiling > 1 {
		return nil
	}
	// No overrides file means no overrides; an unreadable one fails open.
	raw := json.RawMessage(`[]`)
	overridesPath := path("AGENTCTL_ROUTE_OVERRIDES", ".local/state/agentctl/route-overrides.json")
	if _, err := os.Stat(overridesPath); !errors.Is(err, fs.ErrNotExist) && !readAccountJSON(overridesPath, &raw) {
		return nil
	}
	// agentctl accepts both a bare array and the v1 envelope.
	var routes struct {
		SchemaVersion int             `json:"schema_version"`
		Overrides     []quotaOverride `json:"overrides"`
	}
	if raw[0] == '[' {
		if json.Unmarshal(raw, &routes.Overrides) != nil {
			return nil
		}
	} else if json.Unmarshal(raw, &routes) != nil || routes.Overrides == nil || (routes.SchemaVersion != 0 && routes.SchemaVersion != 1) {
		return nil
	}
	for _, o := range routes.Overrides {
		if o.Target == "" || (o.Ceiling != nil && (*o.Ceiling <= 0 || *o.Ceiling > 1)) || (o.ReservePerDay != nil && (*o.ReservePerDay < 0 || *o.ReservePerDay > 1)) {
			return nil
		}
		untilReset := o.UntilResetAccount != "" && !o.UntilResetAt.IsZero()
		untilConsumed := o.UntilResetConsumedAccount != "" && o.InitialResetCredits != nil
		if o.ExpiresAt.IsZero() && !untilReset && !untilConsumed {
			return nil
		}
		switch o.Action {
		case "reserve":
			if o.ReservePerDay == nil && o.Ceiling == nil {
				return nil
			}
		case "exclude", "drain", "prefer", "pin":
		default:
			return nil
		}
	}
	return &quotaSnapshot{
		facts: facts, accounts: profile.Policy.Accounts, scoring: scoring,
		maxAge: time.Duration(age) * time.Second, overrides: routes.Overrides,
	}
}

func (s *quotaSnapshot) active(o quotaOverride, now time.Time) bool {
	if (!o.ExpiresAt.IsZero() && !now.Before(o.ExpiresAt)) || (!o.UntilResetAt.IsZero() && !now.Before(o.UntilResetAt)) {
		return false
	}
	for _, a := range s.facts.Accounts {
		if a.ID == o.UntilResetConsumedAccount && o.InitialResetCredits != nil && a.ResetCreditsAvailable < *o.InitialResetCredits {
			return false
		}
		if a.ID == o.UntilResetAccount && !o.UntilResetAt.IsZero() {
			for _, w := range a.Windows {
				if !shortQuotaWindow(w.Name) && w.ResetsAt.After(o.UntilResetAt) {
					return false
				}
			}
		}
	}
	return true
}

func shortQuotaWindow(name string) bool {
	name = strings.ToLower(name)
	return name == "5h" || strings.HasSuffix(name, "-5h")
}

func (s quotaScoring) longCeiling(reserve float64, left time.Duration) float64 {
	hours := left.Hours()
	if hours < 0 {
		return s.BaseCeilingLong
	}
	ceiling := max(0, s.BaseCeilingLong-reserve*max(hours, s.FinalDrainHours)/24)
	if hours < s.FinalDrainHours {
		ceiling += (s.FinalDrainCeiling - ceiling) * (1 - hours/s.FinalDrainHours)
	}
	return math.Round(ceiling*1e6) / 1e6
}

type quotaDecision struct {
	Admitting       bool
	account, reason string
	used, ceiling   *float64
}

func (g *quotaGate) EvaluateRuntime(rt Runtime, command string) quotaDecision {
	if g == nil {
		return quotaDecision{Admitting: true}
	}
	return g.evaluateAccounts(g.account(rt, command))
}

// evaluateAccounts admits when any named account is under its ceiling, and
// fails open when an account cannot be named.
func (g *quotaGate) evaluateAccounts(ids ...string) quotaDecision {
	open := quotaDecision{Admitting: true}
	if g == nil || len(ids) == 0 || slices.Contains(ids, "") {
		return open
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !now.Before(g.nextRead) {
		g.snapshot = loadQuotaSnapshot()
		g.nextRead = now.Add(15 * time.Second)
	}
	s := g.snapshot
	if s == nil {
		return open
	}
	var q quotaDecision
	for _, id := range ids {
		if q = s.evaluate(id, now); q.Admitting {
			return q
		}
	}
	return q
}

func (s *quotaSnapshot) evaluate(id string, now time.Time) quotaDecision {
	open := quotaDecision{Admitting: true}
	fresh := func(t time.Time) bool {
		return !t.IsZero() && !t.After(now.Add(accountFactsClockSkew)) && now.Sub(t) <= s.maxAge
	}
	if !fresh(s.facts.GeneratedAt) {
		return open
	}
	var windows []accountFactWindow
	for _, a := range s.facts.Accounts {
		if a.ID == id {
			windows = a.Windows
			break
		}
	}
	if len(windows) == 0 {
		return open
	}
	for _, w := range windows {
		if !fresh(w.ObservedAt) {
			return open
		}
	}
	policy := s.accounts[id]
	if policy.ReservePerDay < 0 || policy.ReservePerDay > 1 || (policy.RoutingMode != "" && policy.RoutingMode != "auto" && policy.RoutingMode != "explicit_only") {
		return open
	}
	var override *float64
	for _, o := range s.overrides {
		if !strings.EqualFold(o.Target, id) || !s.active(o, now) {
			continue
		}
		if o.Action == "exclude" {
			return quotaDecision{account: id, reason: "quota_excluded"}
		}
		if o.ReservePerDay != nil {
			policy.ReservePerDay = *o.ReservePerDay
		}
		if o.Ceiling != nil {
			override = o.Ceiling
		} else if o.Action == "drain" && override == nil {
			override = new(0.99)
		}
	}
	// Report the tightest window, even when its usage or ceiling is zero.
	result := open
	for _, w := range windows {
		if !w.ResetsAt.IsZero() && !w.ResetsAt.After(now) {
			continue
		}
		ceiling := s.scoring.longCeiling(policy.ReservePerDay, w.ResetsAt.Sub(now))
		if shortQuotaWindow(w.Name) {
			ceiling = s.scoring.ShortWindowCeiling
		} else if override != nil {
			ceiling = *override
		}
		if result.used == nil || ceiling-*w.UsedRatio < *result.ceiling-*result.used {
			result = quotaDecision{account: id, Admitting: *w.UsedRatio < ceiling, used: w.UsedRatio, ceiling: &ceiling}
		}
	}
	if !result.Admitting {
		result.reason = "quota_ceiling"
	}
	return result
}

func (d *Daemon) runtimeQuota(rt Runtime) quotaDecision {
	// A built-in runtime backed by an account pool picks its account after
	// claim, so admit while any pooled account is under its ceiling.
	if rt.ProfileID == "" && d.accountPool != nil {
		if pool := d.accountPool.providers[strings.ToLower(rt.Provider)]; len(pool) > 1 {
			ids := make([]string, len(pool))
			for i, spec := range pool {
				ids[i] = spec.FactsID
			}
			return d.quotaGate.evaluateAccounts(ids...)
		}
	}
	var command string
	if rt.ProfileID != "" && d.quotaGate != nil {
		d.mu.Lock()
		command = d.profileLaunchSpecs[rt.ProfileID].path
		d.mu.Unlock()
	}
	return d.quotaGate.EvaluateRuntime(rt, command)
}

func (d *Daemon) applyRuntimeQuota(hr *protocol.RuntimeHeadroom, rt Runtime) {
	q := d.runtimeQuota(rt)
	if q.account == "" {
		return
	}
	hr.QuotaAccount, hr.QuotaReason = q.account, q.reason
	hr.QuotaUsedRatio, hr.QuotaCeiling, hr.QuotaAdmitting = q.used, q.ceiling, &q.Admitting
	hr.Admitting = hr.Admitting && q.Admitting
}
