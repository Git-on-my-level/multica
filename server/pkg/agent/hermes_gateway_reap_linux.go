//go:build linux

package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	hermesGatewayStopGrace = 2 * time.Second
	hermesGatewayTermGrace = 2 * time.Second
	hermesGatewayKillGrace = 2 * time.Second
)

type hermesGatewayPIDRecord struct {
	Kind       string `json:"kind"`
	PID        int    `json:"pid"`
	StartTime  uint64 `json:"start_time"`
	HermesHome string `json:"hermes_home"`
}

type hermesGatewayReaper struct {
	pgid  int
	start uint64
}

// prepareHermesTaskGatewayReap retains the detached owner's exact process
// incarnation before the CLI stop runs. Hermes starts that owner in a new
// session, so the ACP wrapper's process group cannot reach it after the wrapper
// exits. Cleanup still runs when the CLI stop fails or reports success without
// waiting for the owner; only the recorded home's start-time-fenced group is
// signalled.
func prepareHermesTaskGatewayReap(home string) func() error {
	reaper, err := captureHermesTaskGateway(home)
	return func() error {
		if err != nil {
			return err
		}
		if reaper == nil {
			return nil
		}
		return reaper.reap()
	}
}

func captureHermesTaskGateway(home string) (*hermesGatewayReaper, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Lstat("gateway.pid")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to reap Hermes through non-local gateway.pid")
	}
	f, err := root.Open("gateway.pid")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(err, fmt.Errorf("Hermes gateway.pid changed while it was read"))
	}
	const maxPIDBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxPIDBytes+1))
	if err != nil || len(data) > maxPIDBytes {
		return nil, errors.Join(err, fmt.Errorf("invalid Hermes gateway.pid size"))
	}
	var record hermesGatewayPIDRecord
	if err := json.Unmarshal(data, &record); err != nil {
		// Older Hermes releases wrote a bare PID. The CLI remains their cleanup
		// path; without a recorded incarnation there is no safe fallback.
		return nil, nil
	}
	if record.StartTime == 0 && record.Kind == "" && record.HermesHome == "" {
		return nil, nil
	}
	if record.Kind != "hermes-gateway" || record.PID <= 0 || record.PID > math.MaxInt32 || record.StartTime == 0 {
		return nil, fmt.Errorf("Hermes gateway.pid does not prove a start-time-fenced owner")
	}
	wantHome, err := filepath.Abs(home)
	if err != nil || !filepath.IsAbs(record.HermesHome) || filepath.Clean(record.HermesHome) != wantHome {
		return nil, fmt.Errorf("Hermes gateway.pid belongs to a different home")
	}
	process, err := readUnixProcessInfo(record.PID)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if process.start != record.StartTime || process.pgid != record.PID {
		return nil, fmt.Errorf("Hermes gateway PID %d no longer matches its recorded process group incarnation", record.PID)
	}
	return &hermesGatewayReaper{pgid: record.PID, start: record.StartTime}, nil
}

func (r *hermesGatewayReaper) reap() error {
	gone, err := r.waitGone(hermesGatewayStopGrace)
	if err != nil || gone {
		return err
	}
	if err := r.signal(syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	gone, err = r.waitGone(hermesGatewayTermGrace)
	if err != nil || gone {
		return err
	}
	if err := r.signal(syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	gone, err = r.waitGone(hermesGatewayKillGrace)
	if err != nil {
		return err
	}
	if !gone {
		return fmt.Errorf("Hermes gateway process group %d still active after bounded TERM/KILL cleanup", r.pgid)
	}
	return nil
}

func (r *hermesGatewayReaper) signal(sig syscall.Signal) error {
	if err := r.checkLeaderIncarnation(); err != nil {
		return err
	}
	return syscall.Kill(-r.pgid, sig)
}

func (r *hermesGatewayReaper) checkLeaderIncarnation() error {
	process, err := readUnixProcessInfo(r.pgid)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if process.start != r.start || process.pgid != r.pgid {
		return fmt.Errorf("refusing to signal reused Hermes gateway PID %d", r.pgid)
	}
	return nil
}

func (r *hermesGatewayReaper) waitGone(timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Kill(-r.pgid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if err := r.checkLeaderIncarnation(); err != nil {
			return false, err
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}
