package daemon

import (
	"context"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/multica-ai/multica/server/pkg/protocol"
)

const (
	// DefaultMaxCPUPct is the default CPU utilization ceiling below which a
	// daemon admits new task claims.
	DefaultMaxCPUPct = 80.0
	// DefaultMaxRAMPct is the default RAM utilization ceiling below which a
	// daemon admits new task claims.
	DefaultMaxRAMPct = 85.0

	EnvMaxCPUPct           = "MULTICA_MAX_CPU_PCT"
	EnvMaxRAMPct           = "MULTICA_MAX_RAM_PCT"
	EnvRuntimeCapabilities = "MULTICA_RUNTIME_CAPABILITIES"

	defaultHeadroomCacheTTL = 5 * time.Second
)

// HeadroomSample is a single point-in-time CPU and RAM utilization reading,
// expressed as percentages in [0, 100].
type HeadroomSample struct {
	CPUPct float64
	RAMPct float64
}

// HeadroomSampler reads current host CPU and RAM utilization.
type HeadroomSampler func(ctx context.Context) (HeadroomSample, error)

// defaultHeadroomSamplerFactory builds the default OS sampler for New().
// Overridable in TestMain so unrelated daemon tests never flake on host load.
var defaultHeadroomSamplerFactory = newOSHeadroomSampler

// DetectRuntimeCapabilities returns the normalized capability tags for this
// host and provider, combining OS (darwin -> macos, linux, windows), arch,
// provider, and any comma-separated tags in MULTICA_RUNTIME_CAPABILITIES.
func DetectRuntimeCapabilities(provider string) []string {
	return DetectRuntimeCapabilitiesFor(runtime.GOOS, runtime.GOARCH, provider, os.Getenv(EnvRuntimeCapabilities))
}

// DetectRuntimeCapabilitiesFor is the pure, deterministic core behind
// DetectRuntimeCapabilities.
func DetectRuntimeCapabilitiesFor(goos, goarch, provider, extraCSV string) []string {
	osTag := normalizeOSCapability(goos)
	raw := []string{osTag, goarch, provider}
	if strings.TrimSpace(extraCSV) != "" {
		raw = append(raw, strings.Split(extraCSV, ",")...)
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		tag := strings.ToLower(strings.TrimSpace(item))
		if tag == "" {
			continue
		}
		if _, dup := seen[tag]; dup {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	sort.Strings(out)
	return out
}

func normalizeOSCapability(goos string) string {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "darwin":
		return "macos"
	default:
		return strings.ToLower(strings.TrimSpace(goos))
	}
}

// HeadroomGate evaluates host CPU/RAM utilization against configured ceilings
// and caches samples for a short TTL so rapid polls and heartbeats do not
// repeatedly invoke OS probes.
type HeadroomGate struct {
	maxCPUPct float64
	maxRAMPct float64
	sampler   HeadroomSampler
	cacheTTL  time.Duration
	now       func() time.Time

	mu        sync.Mutex
	hasCached bool
	cachedAt  time.Time
	cached    protocol.RuntimeHeadroom
}

// NewHeadroomGateFromEnv constructs a HeadroomGate using MULTICA_MAX_CPU_PCT
// and MULTICA_MAX_RAM_PCT (defaulting to 80% CPU and 85% RAM).
func NewHeadroomGateFromEnv(sampler HeadroomSampler) *HeadroomGate {
	maxCPU := parseHeadroomPctEnv(EnvMaxCPUPct, DefaultMaxCPUPct)
	maxRAM := parseHeadroomPctEnv(EnvMaxRAMPct, DefaultMaxRAMPct)
	return NewHeadroomGate(maxCPU, maxRAM, sampler)
}

// NewHeadroomGate constructs a HeadroomGate with explicit thresholds and sampler.
func NewHeadroomGate(maxCPUPct, maxRAMPct float64, sampler HeadroomSampler) *HeadroomGate {
	if maxCPUPct <= 0 || maxCPUPct > 100 {
		maxCPUPct = DefaultMaxCPUPct
	}
	if maxRAMPct <= 0 || maxRAMPct > 100 {
		maxRAMPct = DefaultMaxRAMPct
	}
	return &HeadroomGate{
		maxCPUPct: maxCPUPct,
		maxRAMPct: maxRAMPct,
		sampler:   sampler,
		cacheTTL:  defaultHeadroomCacheTTL,
		now:       time.Now,
	}
}

func parseHeadroomPctEnv(key string, fallback float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 100 {
		return fallback
	}
	return v
}

// Evaluate samples (or returns the cached) host headroom snapshot and admission
// decision. If no sampler is configured or sampling fails, it fails open with
// Admitting=true so transient telemetry errors never strand a healthy worker.
func (g *HeadroomGate) Evaluate(ctx context.Context) protocol.RuntimeHeadroom {
	if g == nil {
		return protocol.RuntimeHeadroom{
			MaxCPUPct: DefaultMaxCPUPct,
			MaxRAMPct: DefaultMaxRAMPct,
			Admitting: true,
		}
	}

	nowFn := g.now
	if nowFn == nil {
		nowFn = time.Now
	}

	g.mu.Lock()
	if g.hasCached && g.cacheTTL > 0 && nowFn().Sub(g.cachedAt) < g.cacheTTL {
		snap := g.cached
		g.mu.Unlock()
		return snap
	}
	g.mu.Unlock()

	snap := protocol.RuntimeHeadroom{
		MaxCPUPct: g.maxCPUPct,
		MaxRAMPct: g.maxRAMPct,
		Admitting: true,
	}
	if g.sampler != nil {
		sample, err := g.sampler(ctx)
		if err == nil {
			cpuPct := clampPct(sample.CPUPct)
			ramPct := clampPct(sample.RAMPct)
			snap.CPUPct = math.Round(cpuPct*10) / 10
			snap.RAMPct = math.Round(ramPct*10) / 10
			snap.Admitting = cpuPct < g.maxCPUPct && ramPct < g.maxRAMPct
		}
	}

	g.mu.Lock()
	g.cached = snap
	g.cachedAt = nowFn()
	g.hasCached = true
	g.mu.Unlock()
	return snap
}

func clampPct(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// parseLinuxProcStat parses the aggregate "cpu ..." line from /proc/stat into
// (busyTicks, totalTicks).
func parseLinuxProcStat(content string) (busy uint64, total uint64, err error) {
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return 0, 0, fmt.Errorf("unexpected /proc/stat cpu line")
		}
		var vals []uint64
		for _, f := range fields[1:] {
			n, parseErr := strconv.ParseUint(f, 10, 64)
			if parseErr != nil {
				return 0, 0, parseErr
			}
			vals = append(vals, n)
			total += n
		}
		idle := vals[3]
		if len(vals) > 4 {
			idle += vals[4] // iowait
		}
		if total >= idle {
			busy = total - idle
		}
		return busy, total, nil
	}
	return 0, 0, fmt.Errorf("cpu line not found in /proc/stat")
}

// parseLinuxMemInfo computes RAM usage percentage from /proc/meminfo using
// MemTotal and MemAvailable (falling back to MemFree + Buffers + Cached).
func parseLinuxMemInfo(content string) (float64, error) {
	var memTotal, memAvail, memFree, buffers, cached uint64
	var hasAvail bool
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			memTotal = val
		case "MemAvailable:":
			memAvail = val
			hasAvail = true
		case "MemFree:":
			memFree = val
		case "Buffers:":
			buffers = val
		case "Cached:":
			cached = val
		}
	}
	if memTotal == 0 {
		return 0, fmt.Errorf("MemTotal not found in /proc/meminfo")
	}
	if !hasAvail {
		memAvail = memFree + buffers + cached
	}
	if memAvail >= memTotal {
		return 0, nil
	}
	return float64(memTotal-memAvail) / float64(memTotal) * 100.0, nil
}

// parseDarwinPSCPU sums per-process %CPU output from `ps -A -o %cpu` and
// normalizes by numCPU to yield [0, 100].
func parseDarwinPSCPU(output string, numCPU int) (float64, error) {
	if numCPU <= 0 {
		numCPU = 1
	}
	var sum float64
	var parsed int
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.EqualFold(trimmed, "%cpu") {
			continue
		}
		v, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			continue
		}
		sum += v
		parsed++
	}
	if parsed == 0 {
		return 0, fmt.Errorf("no cpu values parsed from ps output")
	}
	return clampPct(sum / float64(numCPU)), nil
}

// parseDarwinVMStat computes RAM utilization percentage from `vm_stat` output
// and total physical memory in bytes (active + wired + compressor pages).
func parseDarwinVMStat(output string, totalBytes uint64) (float64, error) {
	if totalBytes == 0 {
		return 0, fmt.Errorf("total memory bytes is zero")
	}
	var pageSize uint64 = 4096
	var active, wired, compressed uint64
	for _, line := range strings.Split(output, "\n") {
		if idx := strings.Index(line, "page size of "); idx >= 0 {
			rest := line[idx+len("page size of "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				if ps, err := strconv.ParseUint(fields[0], 10, 64); err == nil && ps > 0 {
					pageSize = ps
				}
			}
			continue
		}
		key, valStr, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		valStr = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(valStr), "."))
		n, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Pages active":
			active = n
		case "Pages wired down":
			wired = n
		case "Pages occupied by compressor":
			compressed = n
		}
	}
	usedBytes := (active + wired + compressed) * pageSize
	return clampPct(float64(usedBytes) / float64(totalBytes) * 100.0), nil
}

// darwinCPUTicks are the kernel's cumulative CPU ticks, summed over all CPUs.
// The counters are 32 bits wide and wrap within weeks on a many-core host, so
// only the unsigned difference of two readings means anything.
type darwinCPUTicks struct {
	user, system, idle, nice uint32
}

// busyPctSince returns the share of CPU time spent busy since prev, and false
// when no tick has passed.
func (t darwinCPUTicks) busyPctSince(prev darwinCPUTicks) (float64, bool) {
	busy := uint64(t.user-prev.user) + uint64(t.system-prev.system) + uint64(t.nice-prev.nice)
	total := busy + uint64(t.idle-prev.idle)
	if total == 0 {
		return 0, false
	}
	return clampPct(float64(busy) / float64(total) * 100.0), true
}

// darwinHostStats is one reading of the macOS host counters. usedBytes counts
// active, wired and compressor pages, as parseDarwinVMStat does.
type darwinHostStats struct {
	cpu        darwinCPUTicks
	load1      float64
	usedBytes  uint64
	totalBytes uint64
}

// newDarwinHeadroomSampler turns host counter readings into utilization. It is
// built on every platform so its arithmetic is tested on every platform.
func newDarwinHeadroomSampler(read func() (darwinHostStats, error), numCPU int) HeadroomSampler {
	if numCPU <= 0 {
		numCPU = 1
	}
	var (
		mu      sync.Mutex
		hasPrev bool
		prev    darwinCPUTicks
	)
	return func(context.Context) (HeadroomSample, error) {
		mu.Lock()
		defer mu.Unlock()
		stats, err := read()
		if err != nil {
			return HeadroomSample{}, err
		}
		if stats.totalBytes == 0 {
			return HeadroomSample{}, fmt.Errorf("total memory bytes is zero")
		}
		// Cold first sample: approximate from the 1-minute load average, as on
		// Linux, rather than block for a sleep window.
		cpuPct := clampPct(stats.load1 / float64(numCPU) * 100.0)
		if hasPrev {
			if pct, ok := stats.cpu.busyPctSince(prev); ok {
				cpuPct = pct
			}
		}
		prev, hasPrev = stats.cpu, true
		return HeadroomSample{
			CPUPct: cpuPct,
			RAMPct: clampPct(float64(stats.usedBytes) / float64(stats.totalBytes) * 100.0),
		}, nil
	}
}

func (d *Daemon) currentHeadroom(ctx context.Context) *protocol.RuntimeHeadroom {
	if d == nil || d.headroomGate == nil {
		return nil
	}
	hr := d.headroomGate.Evaluate(ctx)
	hr.ActiveTasks = int(d.activeTasks.Load())
	hr.MaxTasks = d.cfg.MaxConcurrentTasks
	return &hr
}

func (d *Daemon) enrichRegisterRuntimes(ctx context.Context, entries []map[string]string) []map[string]any {
	hr := d.currentHeadroom(ctx)
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		enriched := make(map[string]any, len(entry)+2)
		for k, v := range entry {
			enriched[k] = v
		}
		enriched["capabilities"] = DetectRuntimeCapabilities(entry["type"])
		if hr != nil {
			hrCopy := *hr
			d.applyRuntimeQuota(&hrCopy, Runtime{Provider: entry["type"], Name: entry["name"], ProfileID: entry["profile_id"]})
			enriched["headroom"] = &hrCopy
		}
		out = append(out, enriched)
	}
	return out
}

func (d *Daemon) buildHeartbeatPayload(ctx context.Context, runtimeID string) protocol.DaemonHeartbeatRequestPayload {
	payload := protocol.DaemonHeartbeatRequestPayload{
		RuntimeID:            runtimeID,
		SupportsBatchImport:  true,
		SupportsQueuedUpdate: true,
		Headroom:             d.currentHeadroom(ctx),
	}
	if rt := d.findRuntime(runtimeID); rt != nil {
		payload.Capabilities = DetectRuntimeCapabilities(rt.Provider)
		if payload.Headroom != nil {
			d.applyRuntimeQuota(payload.Headroom, *rt)
		}
	}
	return payload
}
