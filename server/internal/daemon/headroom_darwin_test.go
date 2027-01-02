//go:build darwin

package daemon

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The kernel rejects a count below its first revision of each struct.
func TestDarwinHostStatsLayout(t *testing.T) {
	if hostCPULoadInfoCount != 4 || hostVMInfo64Count != 38 {
		t.Fatalf("counts = %d, %d; want 4, 38", hostCPULoadInfoCount, hostVMInfo64Count)
	}
	if off := unsafe.Offsetof(machVMStatistics64{}.CompressorPageCount); off != 128 {
		t.Fatalf("compressor_page_count at offset %d, want 128", off)
	}
}

func TestDarwinHostStatsReadsThisHost(t *testing.T) {
	first, err := readDarwinHostStats()
	if err != nil {
		t.Fatal(err)
	}
	memsize, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		t.Fatal(err)
	}
	if first.totalBytes != memsize || first.usedBytes == 0 || first.usedBytes > memsize {
		t.Fatalf("memory = %d of %d, want a non-zero part of %d", first.usedBytes, first.totalBytes, memsize)
	}
	if first.load1 < 0 || first.load1 > 10000 {
		t.Fatalf("load1 = %v", first.load1)
	}
	time.Sleep(200 * time.Millisecond)
	second, err := readDarwinHostStats()
	if err != nil {
		t.Fatal(err)
	}
	if pct, ok := second.cpu.busyPctSince(first.cpu); !ok || pct < 0 || pct > 100 {
		t.Fatalf("no CPU ticks in 200ms: %+v then %+v", first.cpu, second.cpu)
	}
	if _, err := newOSHeadroomSampler()(context.Background()); err != nil {
		t.Fatal(err)
	}
}
