//go:build !windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// hermesGatewayReserved reports whether a gateway still owns home. Hermes holds
// a flock on gateway.lock for as long as it does and never deletes the file, so
// neither the file nor a missing PID record says anything about the process.
func hermesGatewayReserved(home string) (bool, error) {
	path := filepath.Join(home, "gateway.lock")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("refusing non-local Hermes gateway lock")
	}
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW, 0)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, unix.Flock(int(f.Fd()), unix.LOCK_UN)
}

// Send SIGTERM first on Unix so Hermes runs its SessionDB WAL checkpoint
// cleanly (~200ms) before escalating to SIGKILL on timeout.
func hermesGatewayCancelSignal() syscall.Signal { return syscall.SIGTERM }

func hermesGatewayWaitDelay() time.Duration { return 10 * time.Second }
