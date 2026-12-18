//go:build linux

package daemon

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

func newOSHeadroomSampler() HeadroomSampler {
	var (
		mu       sync.Mutex
		hasPrev  bool
		prevBusy uint64
		prevTot  uint64
	)
	return func(_ context.Context) (HeadroomSample, error) {
		memRaw, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return HeadroomSample{}, err
		}
		ramPct, err := parseLinuxMemInfo(string(memRaw))
		if err != nil {
			return HeadroomSample{}, err
		}

		statRaw, err := os.ReadFile("/proc/stat")
		if err != nil {
			return HeadroomSample{}, err
		}
		busy, total, err := parseLinuxProcStat(string(statRaw))
		if err != nil {
			return HeadroomSample{}, err
		}

		mu.Lock()
		defer mu.Unlock()
		var cpuPct float64
		if hasPrev && total > prevTot {
			dBusy := busy - prevBusy
			dTot := total - prevTot
			cpuPct = clampPct(float64(dBusy) / float64(dTot) * 100.0)
		} else {
			// Cold first sample: approximate from 1-minute load average so we
			// never block for a sleep window during startup or heartbeats.
			if loadRaw, lerr := os.ReadFile("/proc/loadavg"); lerr == nil {
				if fields := strings.Fields(string(loadRaw)); len(fields) > 0 {
					if load1, perr := strconv.ParseFloat(fields[0], 64); perr == nil {
						cpus := runtime.NumCPU()
						if cpus <= 0 {
							cpus = 1
						}
						cpuPct = clampPct(load1 / float64(cpus) * 100.0)
					}
				}
			}
		}
		prevBusy = busy
		prevTot = total
		hasPrev = true

		return HeadroomSample{
			CPUPct: cpuPct,
			RAMPct: ramPct,
		}, nil
	}
}
