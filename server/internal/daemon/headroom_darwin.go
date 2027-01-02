//go:build darwin

package daemon

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func newOSHeadroomSampler() HeadroomSampler {
	return newDarwinHeadroomSampler(readDarwinHostStats, runtime.NumCPU())
}

// Flavors and sizes from <mach/host_info.h>. Counts are in 32-bit words.
const (
	hostCPULoadInfo = 3
	hostVMInfo64    = 4

	hostCPULoadInfoCount = uint32(unsafe.Sizeof(machCPULoadInfo{}) / 4)
	hostVMInfo64Count    = uint32(unsafe.Sizeof(machVMStatistics64{}) / 4)
)

// machCPULoadInfo is host_cpu_load_info: ticks since boot, summed over all
// CPUs.
type machCPULoadInfo struct {
	User, System, Idle, Nice uint32
}

// machVMStatistics64 is the first revision of vm_statistics64. The kernel
// fills as many words as the caller's count asks for, so fields later releases
// append do not change what is read here.
type machVMStatistics64 struct {
	FreeCount, ActiveCount, InactiveCount, WireCount                  uint32
	ZeroFill, Reactivations, Pageins, Pageouts, Faults, CowFaults     uint64
	Lookups, Hits, Purges                                             uint64
	PurgeableCount, SpeculativeCount                                  uint32
	Decompressions, Compressions, Swapins, Swapouts                   uint64
	CompressorPageCount, ThrottledCount, ExternalCount, InternalCount uint32
	TotalUncompressedPagesInCompressor                                uint64
}

// machHost is this process's send right to the host port. mach_host_self adds
// a reference on every call, so it is taken once.
var machHost = sync.OnceValue(func() uintptr {
	port, _, _ := syscall_syscall6(libc_mach_host_self_trampoline_addr, 0, 0, 0, 0, 0, 0)
	return port
})

func readDarwinHostStats() (darwinHostStats, error) {
	var out darwinHostStats
	host := machHost()

	var err error
	if out.totalBytes, err = unix.SysctlUint64("hw.memsize"); err != nil {
		return out, fmt.Errorf("hw.memsize: %w", err)
	}

	// The kernel's page size, which is what the counters are in. Under Rosetta
	// it differs from the process's own.
	var pageSize uintptr
	if kr, _, _ := syscall_syscall6(libc_host_page_size_trampoline_addr, host, uintptr(unsafe.Pointer(&pageSize)), 0, 0, 0, 0); int32(kr) != 0 {
		return out, fmt.Errorf("host_page_size: kern_return %d", int32(kr))
	}

	var vm machVMStatistics64
	count := hostVMInfo64Count
	if kr, _, _ := syscall_syscall6(libc_host_statistics64_trampoline_addr, host, hostVMInfo64, uintptr(unsafe.Pointer(&vm)), uintptr(unsafe.Pointer(&count)), 0, 0); int32(kr) != 0 {
		return out, fmt.Errorf("host_statistics64: kern_return %d", int32(kr))
	}
	out.usedBytes = (uint64(vm.ActiveCount) + uint64(vm.WireCount) + uint64(vm.CompressorPageCount)) * uint64(pageSize)

	var load machCPULoadInfo
	count = hostCPULoadInfoCount
	if kr, _, _ := syscall_syscall6(libc_host_statistics_trampoline_addr, host, hostCPULoadInfo, uintptr(unsafe.Pointer(&load)), uintptr(unsafe.Pointer(&count)), 0, 0); int32(kr) != 0 {
		return out, fmt.Errorf("host_statistics: kern_return %d", int32(kr))
	}
	out.cpu = darwinCPUTicks{user: load.User, system: load.System, idle: load.Idle, nice: load.Nice}

	// struct loadavg { fixpt_t ldavg[3]; long fscale; }. Only the first sample
	// needs it, so a failure leaves it zero.
	if raw, lerr := unix.SysctlRaw("vm.loadavg"); lerr == nil && len(raw) >= 24 {
		if scale := binary.LittleEndian.Uint64(raw[16:]); scale > 0 {
			out.load1 = float64(binary.LittleEndian.Uint32(raw)) / float64(scale)
		}
	}
	return out, nil
}

// Implemented in the runtime package (runtime/sys_darwin.go), which keeps this
// name available to golang.org/x/sys/unix and its copies.
//
//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

var (
	libc_mach_host_self_trampoline_addr    uintptr
	libc_host_page_size_trampoline_addr    uintptr
	libc_host_statistics_trampoline_addr   uintptr
	libc_host_statistics64_trampoline_addr uintptr
)

//go:cgo_import_dynamic libc_mach_host_self mach_host_self "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_host_page_size host_page_size "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_host_statistics host_statistics "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_host_statistics64 host_statistics64 "/usr/lib/libSystem.B.dylib"
