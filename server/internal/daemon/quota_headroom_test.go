package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const quotaTestFacts = `{
 "schema_version":1,"generated_at":"2026-12-21T00:00:00Z",
 "accounts":[
  {"id":"codex","windows":[
    {"name":"weekly","used_ratio":0.85,"observed_at":"2026-12-21T00:00:00Z","resets_at":"2026-12-24T00:00:00Z"},
    {"name":"5h","used_ratio":0.20,"observed_at":"2026-12-21T00:00:00Z"}]},
  {"id":"codex-2","windows":[{"name":"weekly","used_ratio":0.0,"observed_at":"2026-12-21T00:00:00Z"}]}
 ]}`
const quotaTestConfig = `{"default_profile":"test","profiles":{"test":{
 "routing_policy":{"accounts":{"codex":{"reserve_per_day":0.05,"routing_mode":"auto"}}}
}}}`

func writeQuotaInput(t *testing.T, key, body string) {
	t.Helper()
	if err := os.WriteFile(os.Getenv(key), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func quotaFixture(t *testing.T) *quotaGate {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MULTICA_QUOTA_GATE", "")
	t.Setenv("MULTICA_RUNTIME_ACCOUNTS", "")
	for k, v := range map[string]string{
		"MULTICA_CAPACITY_FACTS":   quotaTestFacts,
		"MULTICA_AGENTCTL_CONFIG":  quotaTestConfig,
		"AGENTCTL_ROUTE_OVERRIDES": `{"schema_version":1,"overrides":[]}`,
	} {
		t.Setenv(k, filepath.Join(dir, k))
		writeQuotaInput(t, k, v)
	}
	g := newQuotaGate()
	g.now = func() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
	return g
}

func TestQuotaAccountMapping(t *testing.T) {
	t.Setenv("MULTICA_QUOTA_GATE", "on")
	t.Setenv("MULTICA_RUNTIME_ACCOUNTS", "custom=codex-2, special=claude-2")
	g := newQuotaGate()
	for _, tc := range []struct{ provider, name, profile, command, want string }{
		{"codex", "", "", "", "codex"},
		{"codex", "", "", "/bin/codex_2", "codex-2"},
		{"claude", "", "", "", "claude-1"},
		{"claude-code", "", "claude_2", "", "claude-2"},
		{"claude", "", "", "/bin/claude-3", "claude-3"},
		{"codex", "codex-3", "", "", "codex-3"},
		{"codex", "", "", "/opt/codex-1/codex", "codex"},
		{"cursor", "", "", "", ""},
		{"cursor", "cursor-1", "", "", "cursor-1"},
		{"cursor", "cursor-2", "", "", "cursor-2"},
		{"antigravity", "", "", "", "antigravity"},
		{"grok", "", "", "", "xai"},
		{"zcode", "", "", "", "zai"},
		{"unknown", "", "", "", ""},
		{"custom", "", "", "", "codex-2"},
		{"custom", "", "special", "", "claude-2"},
	} {
		rt := Runtime{Provider: tc.provider, Name: tc.name, ProfileID: tc.profile}
		if got := g.account(rt, tc.command); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestQuotaReserveAndFinalDrain(t *testing.T) {
	scoring := quotaScoring{BaseCeilingLong: .95, FinalDrainHours: 6, FinalDrainCeiling: .99}
	for hours, want := range map[int]float64{480: 0, 72: .80, 24: .90, 6: .9375, 3: .96375, 0: .99} {
		if got := scoring.longCeiling(.05, time.Duration(hours)*time.Hour); got != want {
			t.Errorf("%dh: got %v want %v", hours, got, want)
		}
	}
}

func TestQuotaFailOpen(t *testing.T) {
	rt := Runtime{Provider: "codex"}
	g := quotaFixture(t)
	if q := g.EvaluateRuntime(rt, ""); q.Admitting || q.reason != "quota_ceiling" {
		t.Fatalf("fixture should block: %+v", q)
	}
	for _, off := range []string{"0", "false", "OFF"} {
		t.Setenv("MULTICA_QUOTA_GATE", off)
		if !newQuotaGate().EvaluateRuntime(rt, "").Admitting {
			t.Fatalf("kill switch %q ignored", off)
		}
	}
	for _, k := range []string{"MULTICA_CAPACITY_FACTS", "MULTICA_AGENTCTL_CONFIG", "AGENTCTL_ROUTE_OVERRIDES"} {
		for _, problem := range []string{"missing", "malformed", "directory"} {
			t.Run(k+"/"+problem, func(t *testing.T) {
				gate := quotaFixture(t)
				switch problem {
				case "missing":
					t.Setenv(k, filepath.Join(t.TempDir(), "missing"))
				case "malformed":
					writeQuotaInput(t, k, "{")
				case "directory":
					t.Setenv(k, t.TempDir())
				}
				q := gate.EvaluateRuntime(rt, "")
				if k == "AGENTCTL_ROUTE_OVERRIDES" && problem == "missing" {
					// No overrides file means no overrides, not no gate.
					if q.Admitting || q.reason != "quota_ceiling" {
						t.Fatalf("missing overrides disabled the gate: %+v", q)
					}
					return
				}
				if !q.Admitting || q.account != "" {
					t.Fatalf("unexpected quota: %+v", q)
				}
			})
		}
	}
	for name, replace := range map[string][2]string{
		"missing account": {`"id":"codex"`, `"id":"absent"`},
		"stale facts":     {`"generated_at":"2026-12-21`, `"generated_at":"2026-12-20`},
		"stale sibling":   {`0.20,"observed_at":"2026-12-21`, `0.20,"observed_at":"2026-12-20`},
		"missing usage":   {`"used_ratio":0.20,`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			gate := quotaFixture(t)
			writeQuotaInput(t, "MULTICA_CAPACITY_FACTS", strings.Replace(quotaTestFacts, replace[0], replace[1], 1))
			if !gate.EvaluateRuntime(rt, "").Admitting {
				t.Fatal("invalid facts blocked claim")
			}
		})
	}
}

func TestQuotaObservedAtDefaultsToGeneratedAt(t *testing.T) {
	g := quotaFixture(t)
	writeQuotaInput(t, "MULTICA_CAPACITY_FACTS", strings.ReplaceAll(quotaTestFacts, `"observed_at":"2026-12-21T00:00:00Z",`, ""))
	if q := g.EvaluateRuntime(Runtime{Provider: "codex"}, ""); q.Admitting || q.reason != "quota_ceiling" {
		t.Fatalf("window without observed_at disabled the gate: %+v", q)
	}
}

func TestQuotaAccountPoolRuntime(t *testing.T) {
	pool := func(ids ...string) *accountPool {
		specs := []cli.AccountSpec{{ID: cli.DefaultAccountID, FactsID: ids[0]}}
		for _, id := range ids[1:] {
			specs = append(specs, cli.AccountSpec{ID: id, FactsID: id})
		}
		return &accountPool{providers: map[string][]cli.AccountSpec{"codex": specs}}
	}
	d := &Daemon{quotaGate: quotaFixture(t), accountPool: pool("codex", "codex-2")}
	if q := d.runtimeQuota(Runtime{Provider: "codex"}); !q.Admitting || q.account != "codex-2" {
		t.Fatalf("pooled runtime should admit on codex-2's headroom: %+v", q)
	}
	if d.runtimeQuota(Runtime{Provider: "codex", ProfileID: "p"}).Admitting {
		t.Fatal("custom profile runtime should still be gated")
	}
	writeQuotaInput(t, "AGENTCTL_ROUTE_OVERRIDES", `{"schema_version":1,"overrides":[{"action":"exclude","target":"codex-2","expires_at":"2027-01-01T00:00:00Z"}]}`)
	d.quotaGate.nextRead = time.Time{}
	if q := d.runtimeQuota(Runtime{Provider: "codex"}); q.Admitting {
		t.Fatalf("pool with every account over its ceiling admitted: %+v", q)
	}
	d.accountPool = pool("", "codex-2")
	if !d.runtimeQuota(Runtime{Provider: "codex"}).Admitting {
		t.Fatal("pool account without a facts id should fail open")
	}
}

func TestQuotaCacheAndAge(t *testing.T) {
	for _, age := range []bool{false, true} {
		g := quotaFixture(t)
		now := g.now()
		g.now = func() time.Time { return now }
		if age {
			writeQuotaInput(t, "MULTICA_AGENTCTL_CONFIG", strings.Replace(quotaTestConfig, `"routing_policy"`, `"capacity":{"max_age_seconds":14},"routing_policy"`, 1))
		}
		check := func(want bool) {
			t.Helper()
			if got := g.EvaluateRuntime(Runtime{Provider: "codex"}, "").Admitting; got != want {
				t.Fatalf("at %v got admitting=%v", now, got)
			}
		}
		check(false)
		if !age {
			writeQuotaInput(t, "MULTICA_CAPACITY_FACTS", "{")
		}
		now = now.Add(14 * time.Second)
		check(false)
		now = now.Add(time.Second)
		check(true)
	}
}

func TestQuotaOverridesAndShortWindow(t *testing.T) {
	for _, tc := range []struct {
		name, fields, reason string
		ceiling              float64
	}{
		{"exclude", `"action":"exclude"`, "quota_excluded", 0},
		{"drain", `"action":"drain"`, "", .99},
		{"drain explicit", `"action":"drain","ceiling":0.85`, "quota_ceiling", .85},
		{"reserve", `"action":"reserve","reserve_per_day":0.01`, "", .92},
		{"reserve zero", `"action":"reserve","reserve_per_day":0`, "", .95},
		{"reserve fixed", `"action":"reserve","ceiling":0.88`, "", .88},
		{"short", `"action":"drain"`, "quota_ceiling", .90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := quotaFixture(t)
			now := g.now()
			g.now = func() time.Time { return now }
			writeQuotaInput(t, "AGENTCTL_ROUTE_OVERRIDES", `{"overrides":[{"target":"codex","expires_at":"2026-12-21T00:00:03Z",`+tc.fields+`}]}`)
			if tc.name == "short" {
				writeQuotaInput(t, "MULTICA_CAPACITY_FACTS", strings.Replace(quotaTestFacts, "0.20", "0.90", 1))
			}
			rt := Runtime{Provider: "codex"}
			q := g.EvaluateRuntime(rt, "")
			if q.reason != tc.reason || q.Admitting != (tc.reason == "") || (tc.ceiling != 0 && (q.ceiling == nil || *q.ceiling != tc.ceiling)) {
				t.Fatalf("unexpected decision %+v", q)
			}
			now = now.Add(3 * time.Second)
			if q := g.EvaluateRuntime(rt, ""); q.reason != "quota_ceiling" {
				t.Fatalf("expired: %+v", q)
			}
		})
	}
}

func TestQuotaBatchClaimAndHeartbeatIsolation(t *testing.T) {
	g := quotaFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type claim struct {
		IDs   []string `json:"runtime_ids"`
		Force []string `json:"force_recheck_runtime_ids"`
	}
	requests := make(chan claim, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req claim
		if r.URL.Path != "/api/daemon/tasks/claim" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Errorf("unexpected request %v", r.URL)
			http.Error(w, "bad request", 400)
			return
		}
		select {
		case requests <- req:
		case <-ctx.Done():
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"tasks":[]}`)
	}))
	defer srv.Close()
	d := New(Config{ServerBaseURL: srv.URL, WorkspacesRoot: t.TempDir(), DaemonID: "quota", MaxConcurrentTasks: 2, PollInterval: time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.quotaGate = g
	d.workspaces["ws"] = &workspaceState{workspaceID: "ws", runtimeIDs: []string{"shared", "dedicated"}}
	d.recordProfileLaunch("ws", "custom", "/bin/codex-2", "", nil)
	d.runtimeIndex["shared"] = Runtime{ID: "shared", Provider: "codex"}
	d.runtimeIndex["dedicated"] = Runtime{ID: "dedicated", Provider: "codex", ProfileID: "custom"}
	d.activeTasks.Store(1)
	entries := d.enrichRegisterRuntimes(ctx, []map[string]string{{"type": "codex"}, {"type": "codex", "profile_id": "custom"}})
	for i, id := range []string{"shared", "dedicated"} {
		d.noteWokenRuntime(id)
		for _, hr := range []*protocol.RuntimeHeadroom{entries[i]["headroom"].(*protocol.RuntimeHeadroom), d.buildHeartbeatPayload(ctx, id).Headroom} {
			if hr.Admitting != (i == 1) || hr.QuotaAdmitting == nil || *hr.QuotaAdmitting != hr.Admitting || hr.QuotaAccount != []string{"codex", "codex-2"}[i] || hr.ActiveTasks != 1 {
				t.Fatalf("%s: %+v", id, hr)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.runBatchPoller(ctx, ctx, newTaskSlotSemaphore(1), make(chan struct{}, 1), &sync.WaitGroup{})
	}()
	select {
	case req := <-requests:
		if !slices.Equal(req.IDs, []string{"dedicated"}) || !slices.Equal(req.Force, req.IDs) {
			t.Errorf("claim %+v", req)
		}
	case <-ctx.Done():
		t.Error("missing batch claim")
	}
	cancel()
	<-done
	if d.activeTasks.Load() != 1 {
		t.Fatal("active task count changed")
	}
	d.headroomGate = NewHeadroomGate(80, 85, func(context.Context) (HeadroomSample, error) { return HeadroomSample{CPUPct: 92}, nil })
	if hr := d.buildHeartbeatPayload(context.Background(), "dedicated").Headroom; hr.Admitting || !*hr.QuotaAdmitting {
		t.Fatalf("quota overrode CPU gate: %+v", hr)
	}
}
