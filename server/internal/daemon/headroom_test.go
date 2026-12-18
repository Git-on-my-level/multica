package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectRuntimeCapabilitiesFor(t *testing.T) {
	got := DetectRuntimeCapabilitiesFor("darwin", "arm64", "Codex", " xcode , prod-ro, MACOS , ,desktop-e2e ")
	want := []string{"arm64", "codex", "desktop-e2e", "macos", "prod-ro", "xcode"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DetectRuntimeCapabilitiesFor = %v, want %v", got, want)
	}

	linux := DetectRuntimeCapabilitiesFor("linux", "amd64", "claude", "worker_vm,code_only")
	wantLinux := []string{"amd64", "claude", "code_only", "linux", "worker_vm"}
	if !reflect.DeepEqual(linux, wantLinux) {
		t.Fatalf("DetectRuntimeCapabilitiesFor(linux) = %v, want %v", linux, wantLinux)
	}
}

func TestHeadroomGateEvaluateThresholdsAndCaching(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	var sample atomic.Value
	sample.Store(HeadroomSample{CPUPct: 42.34, RAMPct: 61.76})
	var calls atomic.Int32

	gate := NewHeadroomGate(80, 85, func(_ context.Context) (HeadroomSample, error) {
		calls.Add(1)
		return sample.Load().(HeadroomSample), nil
	})
	gate.cacheTTL = 5 * time.Second
	gate.now = func() time.Time { return now }

	// Below both ceilings -> admitting.
	hr := gate.Evaluate(context.Background())
	if !hr.Admitting {
		t.Fatalf("expected admitting=true, got %+v", hr)
	}
	if hr.CPUPct != 42.3 || hr.RAMPct != 61.8 {
		t.Fatalf("unexpected rounded values: %+v", hr)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 sample call, got %d", calls.Load())
	}

	// Within TTL: cached result returned without re-sampling.
	sample.Store(HeadroomSample{CPUPct: 95, RAMPct: 95})
	now = now.Add(2 * time.Second)
	hr = gate.Evaluate(context.Background())
	if !hr.Admitting || calls.Load() != 1 {
		t.Fatalf("expected cached admitting=true with 1 call, got %+v (calls=%d)", hr, calls.Load())
	}

	// Past TTL: re-samples and blocks on CPU >= 80.
	now = now.Add(4 * time.Second)
	sample.Store(HeadroomSample{CPUPct: 80.0, RAMPct: 40.0})
	hr = gate.Evaluate(context.Background())
	if hr.Admitting {
		t.Fatalf("expected admitting=false at cpu=80.0, got %+v", hr)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 sample calls, got %d", calls.Load())
	}

	// Past TTL: blocks on RAM >= 85 even with low CPU.
	now = now.Add(6 * time.Second)
	sample.Store(HeadroomSample{CPUPct: 15.0, RAMPct: 85.0})
	hr = gate.Evaluate(context.Background())
	if hr.Admitting {
		t.Fatalf("expected admitting=false at ram=85.0, got %+v", hr)
	}
}

func TestHeadroomGateFromEnvAndFailOpen(t *testing.T) {
	t.Setenv(EnvMaxCPUPct, "65")
	t.Setenv(EnvMaxRAMPct, "75")

	gate := NewHeadroomGateFromEnv(func(_ context.Context) (HeadroomSample, error) {
		return HeadroomSample{CPUPct: 66, RAMPct: 50}, nil
	})
	hr := gate.Evaluate(context.Background())
	if hr.Admitting || hr.MaxCPUPct != 65 || hr.MaxRAMPct != 75 {
		t.Fatalf("expected env thresholds 65/75 and admitting=false, got %+v", hr)
	}

	// Invalid env values fall back to defaults (80/85).
	t.Setenv(EnvMaxCPUPct, "not-a-number")
	t.Setenv(EnvMaxRAMPct, "150")
	fallbackGate := NewHeadroomGateFromEnv(func(_ context.Context) (HeadroomSample, error) {
		return HeadroomSample{}, errors.New("probe unavailable")
	})
	hr = fallbackGate.Evaluate(context.Background())
	if !hr.Admitting || hr.MaxCPUPct != DefaultMaxCPUPct || hr.MaxRAMPct != DefaultMaxRAMPct {
		t.Fatalf("expected fail-open with default thresholds 80/85, got %+v", hr)
	}
}

func TestHeadroomOSOutputParsers(t *testing.T) {
	busy1, tot1, err := parseLinuxProcStat("cpu  100 0 50 850 0 0 0 0 0 0\ncpu0 50 0 25 425 0 0 0 0 0 0\n")
	if err != nil {
		t.Fatalf("parseLinuxProcStat: %v", err)
	}
	if busy1 != 150 || tot1 != 1000 {
		t.Fatalf("busy=%d tot=%d, want 150/1000", busy1, tot1)
	}

	ramPct, err := parseLinuxMemInfo("MemTotal:       16000000 kB\nMemFree:         2000000 kB\nMemAvailable:    4000000 kB\n")
	if err != nil {
		t.Fatalf("parseLinuxMemInfo: %v", err)
	}
	if ramPct != 75.0 {
		t.Fatalf("ramPct = %v, want 75.0", ramPct)
	}

	cpuPct, err := parseDarwinPSCPU(" %CPU\n 120.0\n  80.0\n   0.0\n", 4)
	if err != nil {
		t.Fatalf("parseDarwinPSCPU: %v", err)
	}
	if cpuPct != 50.0 {
		t.Fatalf("cpuPct = %v, want 50.0", cpuPct)
	}

	vmStat := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               1000.
Pages active:                             1000.
Pages wired down:                          500.
Pages occupied by compressor:              500.
`
	// Used = 2000 * 16384 = 32768000 bytes; total = 65536000 -> 50%
	darwinRAM, err := parseDarwinVMStat(vmStat, 65536000)
	if err != nil {
		t.Fatalf("parseDarwinVMStat: %v", err)
	}
	if darwinRAM != 50.0 {
		t.Fatalf("darwinRAM = %v, want 50.0", darwinRAM)
	}
}

func TestDaemonBatchPollerSelfGatesOnHeadroom(t *testing.T) {
	var claimCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/daemon/tasks/claim" {
			claimCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tasks":[],"force_rechecked_runtime_ids":[]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	var admitting atomic.Bool
	admitting.Store(false)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := Config{
		ServerBaseURL:      srv.URL,
		WorkspacesRoot:     t.TempDir(),
		DaemonID:           "daemon-headroom-test",
		DeviceName:         "test-box",
		PollInterval:       15 * time.Millisecond,
		HeartbeatInterval:  time.Second,
		MaxConcurrentTasks: 2,
	}
	d := New(cfg, logger)
	d.headroomGate = NewHeadroomGate(80, 85, func(_ context.Context) (HeadroomSample, error) {
		if admitting.Load() {
			return HeadroomSample{CPUPct: 20, RAMPct: 30}, nil
		}
		return HeadroomSample{CPUPct: 95, RAMPct: 40}, nil
	})
	d.headroomGate.cacheTTL = 0

	d.mu.Lock()
	d.workspaces["ws-1"] = &workspaceState{
		workspaceID: "ws-1",
		runtimeIDs:  []string{"rt-1"},
	}
	d.runtimeIndex["rt-1"] = Runtime{ID: "rt-1", Name: "codex", Provider: "codex", Status: "online"}
	d.mu.Unlock()

	pollerCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sem := make(chan int, 2)
	sem <- 0
	sem <- 1
	wakeup := make(chan struct{}, 1)
	var taskWG sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.runBatchPoller(pollerCtx, pollerCtx, sem, wakeup, &taskWG)
	}()

	// While CPU=95% (>=80%), poller must not call claim-batch.
	time.Sleep(80 * time.Millisecond)
	if got := claimCalls.Load(); got != 0 {
		t.Fatalf("expected 0 claim calls while headroom blocked, got %d", got)
	}

	// Drop CPU below ceiling and wake poller: claim-batch should fire promptly.
	admitting.Store(true)
	select {
	case wakeup <- struct{}{}:
	default:
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if claimCalls.Load() > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if claimCalls.Load() == 0 {
		t.Fatal("expected poller to resume claiming after headroom recovered")
	}

	cancel()
	<-done
}

func TestDaemonEnrichRegisterAndHeartbeatPayloads(t *testing.T) {
	t.Setenv(EnvRuntimeCapabilities, "worker_vm,code_only")

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := New(Config{
		WorkspacesRoot:     t.TempDir(),
		MaxConcurrentTasks: 4,
	}, logger)
	d.headroomGate = NewHeadroomGate(80, 85, func(_ context.Context) (HeadroomSample, error) {
		return HeadroomSample{CPUPct: 25, RAMPct: 55}, nil
	})
	d.mu.Lock()
	d.runtimeIndex["rt-1"] = Runtime{ID: "rt-1", Provider: "codex", Status: "online"}
	d.mu.Unlock()

	enriched := d.enrichRegisterRuntimes(context.Background(), []map[string]string{
		{"name": "codex", "type": "codex", "status": "online"},
	})
	if len(enriched) != 1 {
		t.Fatalf("expected 1 enriched runtime, got %d", len(enriched))
	}
	caps, ok := enriched[0]["capabilities"].([]string)
	if !ok || len(caps) == 0 {
		t.Fatalf("expected capabilities slice on enriched runtime, got %T %v", enriched[0]["capabilities"], enriched[0]["capabilities"])
	}

	hb := d.buildHeartbeatPayload(context.Background(), "rt-1")
	if hb.RuntimeID != "rt-1" || hb.Headroom == nil || !hb.Headroom.Admitting || hb.Headroom.CPUPct != 25 || hb.Headroom.RAMPct != 55 {
		t.Fatalf("unexpected heartbeat payload: %+v", hb)
	}
	if len(hb.Capabilities) == 0 {
		t.Fatalf("expected capabilities on heartbeat payload, got %+v", hb.Capabilities)
	}
}
