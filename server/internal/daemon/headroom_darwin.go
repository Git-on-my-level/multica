//go:build darwin

package daemon

import (
	"context"
	"os/exec"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

func newOSHeadroomSampler() HeadroomSampler {
	return func(ctx context.Context) (HeadroomSample, error) {
		sampleCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()

		totalBytes, err := unix.SysctlUint64("hw.memsize")
		if err != nil {
			return HeadroomSample{}, err
		}
		vmOut, err := exec.CommandContext(sampleCtx, "/usr/bin/vm_stat").Output()
		if err != nil {
			return HeadroomSample{}, err
		}
		ramPct, err := parseDarwinVMStat(string(vmOut), totalBytes)
		if err != nil {
			return HeadroomSample{}, err
		}

		psOut, err := exec.CommandContext(sampleCtx, "/bin/ps", "-A", "-o", "%cpu").Output()
		if err != nil {
			return HeadroomSample{}, err
		}
		cpuPct, err := parseDarwinPSCPU(string(psOut), runtime.NumCPU())
		if err != nil {
			return HeadroomSample{}, err
		}

		return HeadroomSample{
			CPUPct: cpuPct,
			RAMPct: ramPct,
		}, nil
	}
}
