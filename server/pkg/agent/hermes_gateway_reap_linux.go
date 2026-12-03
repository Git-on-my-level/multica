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

	"golang.org/x/sys/unix"
)

const (
	hermesGatewayStopGrace = 2 * time.Second
	hermesGatewayTermGrace = 2 * time.Second
	hermesGatewayKillGrace = 2 * time.Second
)

var errHermesGatewayGroupDone = errors.New("Hermes gateway group has no live start-time-fenced member")

type hermesGatewayPIDRecord struct {
	Kind       string `json:"kind"`
	PID        int    `json:"pid"`
	StartTime  uint64 `json:"start_time"`
	HermesHome string `json:"hermes_home"`
}

type hermesGatewayProcess struct {
	start uint64
	fd    int
}

type hermesGatewayReaper struct {
	pgid      int
	start     uint64
	processes map[int]hermesGatewayProcess
}

// prepareHermesTaskGatewayReap retains the detached owner's exact process
// incarnation before the CLI stop runs. Hermes starts that owner in a new
// session, so the ACP wrapper's process group cannot reach it after the wrapper
// exits. Cleanup still runs when the CLI stop fails or reports success without
// waiting for the owner. Linux pidfds fence every signal to the processes
// captured from the recorded home's group; numeric PIDs and executable names
// are never signal targets.
func prepareHermesTaskGatewayReap(home string) func() error {
	reaper, err := captureHermesTaskGateway(home)
	return func() error {
		if err != nil {
			return err
		}
		if reaper == nil {
			return nil
		}
		defer reaper.close()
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
	if process.start != record.StartTime || process.pgid != record.PID || process.zombie {
		return nil, fmt.Errorf("Hermes gateway PID %d no longer matches its recorded process group incarnation", record.PID)
	}
	reaper := &hermesGatewayReaper{
		pgid: record.PID, start: record.StartTime, processes: make(map[int]hermesGatewayProcess),
	}
	if err := reaper.captureLiveGroup(); err != nil {
		reaper.close()
		return nil, err
	}
	return reaper, nil
}

func (r *hermesGatewayReaper) close() {
	for pid, process := range r.processes {
		_ = unix.Close(process.fd)
		delete(r.processes, pid)
	}
}

// captureLiveGroup retains every currently live member while a previously
// retained, start-time-fenced member can still prove the group's identity. The
// recorded leader is the initial anchor; after it exits, another retained group
// member lets cleanup keep discovering descendants without trusting a reused
// numeric PGID after the original group has drained.
func (r *hermesGatewayReaper) captureLiveGroup() (retErr error) {
	if err := r.requireLiveGroupAnchor(nil); err != nil {
		return err
	}
	var added []int
	defer func() {
		// New candidates do not inherit the older captures' trust until an
		// older member has been observed again after enumeration. If every old
		// member exited, the numeric PGID may have been reused mid-scan.
		if retErr == nil {
			return
		}
		for _, pid := range added {
			if process, ok := r.processes[pid]; ok {
				_ = unix.Close(process.fd)
				delete(r.processes, pid)
			}
		}
	}()
	processes, err := listUnixProcessInfos()
	if err != nil {
		return err
	}
	for _, info := range processes {
		if info.pgid != r.pgid || info.zombie {
			continue
		}
		if _, captured := r.processes[info.pid]; captured {
			continue
		}
		fd, err := unix.PidfdOpen(info.pid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return err
		}
		current, err := readUnixProcessInfo(info.pid)
		if errors.Is(err, os.ErrNotExist) || (err == nil && current.zombie) {
			_ = unix.Close(fd)
			continue
		}
		if err != nil {
			_ = unix.Close(fd)
			return err
		}
		if current.start != info.start || current.pgid != r.pgid {
			_ = unix.Close(fd)
			return fmt.Errorf("Hermes gateway process %d changed while it was retained", info.pid)
		}
		r.processes[info.pid] = hermesGatewayProcess{start: info.start, fd: fd}
		added = append(added, info.pid)
	}
	excludeAdded := make(map[int]struct{}, len(added))
	for _, pid := range added {
		excludeAdded[pid] = struct{}{}
	}
	return r.requireLiveGroupAnchor(excludeAdded)
}

func (r *hermesGatewayReaper) requireLiveGroupAnchor(exclude map[int]struct{}) error {
	leader, err := readUnixProcessInfo(r.pgid)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !leader.zombie {
		if leader.start == r.start && leader.pgid == r.pgid {
			return nil
		}
		if len(r.processes) == 0 {
			return fmt.Errorf("refusing to reuse Hermes gateway PID %d for a new incarnation", r.pgid)
		}
	}
	for pid, process := range r.processes {
		if _, skipped := exclude[pid]; skipped {
			continue
		}
		current, err := readUnixProcessInfo(pid)
		if errors.Is(err, os.ErrNotExist) || (err == nil && current.zombie) {
			continue
		}
		if err != nil {
			return err
		}
		if current.start == process.start && current.pgid == r.pgid {
			return nil
		}
	}
	return errHermesGatewayGroupDone
}

func (r *hermesGatewayReaper) reap() error {
	gone, err := r.waitGone(hermesGatewayStopGrace)
	if err != nil || gone {
		return err
	}
	if err := r.signal(syscall.SIGTERM); err != nil {
		return err
	}
	gone, err = r.waitGone(hermesGatewayTermGrace)
	if err != nil || gone {
		return err
	}
	if err := r.signal(syscall.SIGKILL); err != nil {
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
	if err := r.captureLiveGroup(); err != nil && !errors.Is(err, errHermesGatewayGroupDone) {
		return err
	}
	var result error
	for _, process := range r.processes {
		if err := unix.PidfdSendSignal(process.fd, unix.Signal(sig), nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (r *hermesGatewayReaper) waitGone(timeout time.Duration) (bool, error) {
	deadline := time.Now().Add(timeout)
	for {
		captureErr := r.captureLiveGroup()
		if captureErr != nil && !errors.Is(captureErr, errHermesGatewayGroupDone) {
			return false, captureErr
		}
		groupDone := errors.Is(captureErr, errHermesGatewayGroupDone)
		for pid, process := range r.processes {
			current, err := readUnixProcessInfo(pid)
			if errors.Is(err, os.ErrNotExist) || (err == nil && (current.start != process.start || current.zombie)) {
				_ = unix.Close(process.fd)
				delete(r.processes, pid)
				continue
			}
			if err != nil {
				return false, err
			}
		}
		processes, err := listUnixProcessInfos()
		if err != nil {
			return false, err
		}
		live := false
		for _, info := range processes {
			if info.pgid != r.pgid || info.zombie {
				continue
			}
			process, captured := r.processes[info.pid]
			if captured && process.start == info.start {
				live = true
				continue
			}
			if groupDone {
				return false, fmt.Errorf("unretained process %d appeared in Hermes gateway group %d after its last fenced member exited", info.pid, r.pgid)
			}
			live = true
		}
		if !live {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}
