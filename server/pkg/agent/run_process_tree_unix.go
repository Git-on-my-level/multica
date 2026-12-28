//go:build linux || darwin

package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	runProcessTreeObserveInterval        = 250 * time.Millisecond
	runProcessTreeCleanupObserveInterval = 50 * time.Millisecond
	runProcessTreeTERMGrace              = time.Second
	runProcessTreeKillGrace              = 4 * time.Second
)

type runProcessGroupKey struct {
	pgid int
	sid  int
}

type runOwnedProcess struct {
	info     unixProcessInfo
	sid      int
	identity piProcessIdentity
}

type runOwnedProcessTree struct {
	rootPID   int
	rootStart uint64
	rootSID   int
	logger    *slog.Logger
	known     map[int]runOwnedProcess
	groups    map[runProcessGroupKey]uint64 // group leader start time
	sessions  map[int]uint64                // session leader start time
	mu        sync.Mutex
	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
}

var runOwnedProcessTrees = struct {
	sync.Mutex
	byCommand map[*exec.Cmd]*runOwnedProcessTree
}{byCommand: make(map[*exec.Cmd]*runOwnedProcessTree)}

func registerRunOwnedProcessTree(cmd *exec.Cmd, logger *slog.Logger) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("runtime command has no process")
	}
	if logger == nil {
		logger = slog.Default()
	}
	root, err := readUnixProcessInfo(cmd.Process.Pid)
	if err != nil {
		return fmt.Errorf("read runtime process identity: %w", err)
	}
	if root.pid != cmd.Process.Pid || root.pgid != root.pid {
		return fmt.Errorf("runtime process %d did not enter its registered process group", cmd.Process.Pid)
	}
	var sid int
	var identity piProcessIdentity
	if !root.zombie {
		sid, err = unix.Getsid(root.pid)
		if err != nil {
			// A short-lived child can exit and turn zombie between the initial
			// readUnixProcessInfo and Getsid; on Darwin Getsid returns ESRCH on
			// a zombie. Re-check before failing closed.
			if latest, rerr := readUnixProcessInfo(cmd.Process.Pid); rerr == nil && latest.pid == root.pid && latest.start == root.start && latest.zombie {
				root = latest
			} else {
				return fmt.Errorf("read runtime session identity: %w", err)
			}
		}
	}
	if !root.zombie {
		identity, err = capturePiProcessIdentity(root)
		if err != nil {
			if latest, rerr := readUnixProcessInfo(cmd.Process.Pid); rerr == nil && latest.pid == root.pid && latest.start == root.start && latest.zombie {
				root = latest
			} else {
				return fmt.Errorf("retain runtime process identity: %w", err)
			}
		}
	}
	if root.zombie {
		var hasOriginalGroupMember bool
		sid, hasOriginalGroupMember, err = inspectExitedRunProcess(root)
		if err != nil {
			return err
		}
		if !hasOriginalGroupMember {
			return nil
		}
	}
	tree := &runOwnedProcessTree{
		rootPID: root.pid, rootStart: root.start, rootSID: sid, logger: logger,
		known: make(map[int]runOwnedProcess), groups: make(map[runProcessGroupKey]uint64),
		sessions: make(map[int]uint64), stop: make(chan struct{}), done: make(chan struct{}),
	}
	if identity != nil {
		tree.known[root.pid] = runOwnedProcess{info: root, sid: sid, identity: identity}
	}
	// Keep the root group fenced even if a very short-lived command exits before
	// registration. The child remains unreaped until its caller reaches Wait,
	// and a live group member pins the original process-group identity after that.
	tree.groups[runProcessGroupKey{pgid: root.pid, sid: sid}] = root.start
	var snapshotErr error
	if root.zombie {
		snapshotErr = tree.snapshotOwnedGroups()
	} else {
		snapshotErr = tree.snapshot()
	}
	if snapshotErr != nil {
		for _, process := range tree.known {
			process.identity.close()
		}
		return fmt.Errorf("initial run-owned process observation failed: %w", snapshotErr)
	}

	runOwnedProcessTrees.Lock()
	runOwnedProcessTrees.byCommand[cmd] = tree
	runOwnedProcessTrees.Unlock()
	go tree.observe()
	return nil
}

func inspectExitedRunProcess(root unixProcessInfo) (int, bool, error) {
	// A member of the original, still-fenced process group can be registered
	// below. A descendant that escaped that group cannot be safely adopted here.
	all, err := listUnixProcessInfos()
	if err != nil {
		return 0, false, fmt.Errorf("inspect descendants of exited runtime process %d: %w", root.pid, err)
	}
	var rootSID int
	hasOriginalGroupMember := false
	for _, info := range all {
		if info.pid == root.pid || info.start < root.start {
			continue
		}
		if info.pgid == root.pid {
			sid, sidErr := unix.Getsid(info.pid)
			if sidErr != nil {
				if piProcessMissing(info.pid, sidErr) {
					continue
				}
				return 0, false, fmt.Errorf("inspect original process-group member %d for exited runtime process %d: %w", info.pid, root.pid, sidErr)
			}
			if hasOriginalGroupMember && sid != rootSID {
				return 0, false, fmt.Errorf("original process group %d has conflicting session identities", root.pid)
			}
			rootSID, hasOriginalGroupMember = sid, true
			continue
		}
		if cursorUnixIsDescendant(info.pid, root) {
			return 0, false, fmt.Errorf("runtime process %d exited before ownership registration with escaped descendant %d", root.pid, info.pid)
		}
	}
	return rootSID, hasOriginalGroupMember, nil
}

func cleanupRunOwnedProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	runOwnedProcessTrees.Lock()
	tree := runOwnedProcessTrees.byCommand[cmd]
	delete(runOwnedProcessTrees.byCommand, cmd)
	runOwnedProcessTrees.Unlock()
	if tree == nil {
		return nil
	}
	if err := tree.finish(); err != nil {
		tree.logger.Error("run-owned process cleanup unconfirmed", "pid", tree.rootPID, "error", err)
		reportRunProcessCleanupFailure(cmd, err)
		return err
	}
	return nil
}

func (t *runOwnedProcessTree) observe() {
	defer close(t.done)
	ticker := time.NewTicker(runProcessTreeObserveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-ticker.C:
			if err := t.snapshot(); err != nil {
				t.logger.Warn("run-owned process observation failed", "pid", t.rootPID, "error", err)
			}
		}
	}
}

func (t *runOwnedProcessTree) snapshot() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked(false)
}

func (t *runOwnedProcessTree) snapshotOwnedGroups() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked(true)
}

func (t *runOwnedProcessTree) snapshotLocked(scanOwnedGroups bool) error {
	all, err := listUnixProcessInfos()
	if err != nil {
		return fmt.Errorf("list processes: %w", err)
	}
	current := make(map[int]unixProcessInfo, len(all))
	for _, info := range all {
		if !info.zombie {
			current[info.pid] = info
		}
	}

	var observeErr error
	for pid, previous := range t.known {
		info, exists := current[pid]
		if !exists {
			var readErr error
			info, readErr = readUnixProcessInfo(pid)
			if piProcessMissing(pid, readErr) || (readErr == nil && (info.zombie || info.start != previous.info.start)) {
				previous.identity.close()
				delete(t.known, pid)
				continue
			}
			if readErr != nil {
				observeErr = errors.Join(observeErr, fmt.Errorf("inspect retained process %d: %w", pid, readErr))
				continue
			}
			current[pid] = info
		} else if info.start != previous.info.start {
			previous.identity.close()
			delete(t.known, pid)
			continue
		}
		sid, sidErr := unix.Getsid(pid)
		if sidErr != nil {
			if piProcessMissing(pid, sidErr) {
				previous.identity.close()
				delete(t.known, pid)
				continue
			}
			observeErr = errors.Join(observeErr, fmt.Errorf("inspect session for process %d: %w", pid, sidErr))
			continue
		}
		previous.info, previous.sid = info, sid
		t.known[pid] = previous
		t.rememberGroup(info, sid)
		t.rememberSession(info, sid)
	}

	descendants := t.descendantCandidates(current)
	for changed := true; changed; {
		changed = false
		for _, info := range current {
			if known, ok := t.known[info.pid]; ok && known.info.start == info.start {
				continue
			}
			fromRun := descendants[info.pid] && t.belongsToRun(info)
			if !fromRun && !scanOwnedGroups {
				continue
			}
			sid, sidErr := unix.Getsid(info.pid)
			if sidErr != nil {
				if !piProcessMissing(info.pid, sidErr) {
					observeErr = errors.Join(observeErr, fmt.Errorf("inspect session for process %d: %w", info.pid, sidErr))
				}
				continue
			}
			if !fromRun && !t.belongsToOwnedGroup(info, sid) && !t.belongsToOwnedSession(sid) {
				continue
			}
			identity, captureErr := capturePiProcessIdentity(info)
			if captureErr != nil {
				if !piProcessMissing(info.pid, captureErr) {
					observeErr = errors.Join(observeErr, fmt.Errorf("retain process %d: %w", info.pid, captureErr))
				}
				continue
			}
			latest, latestErr := readUnixProcessInfo(info.pid)
			latestSID, latestSIDErr := unix.Getsid(info.pid)
			if latestErr != nil || latestSIDErr != nil || latest.zombie || latest.start != info.start || latest.ppid != info.ppid || latest.pgid != info.pgid || latestSID != sid {
				identity.close()
				continue
			}
			t.known[info.pid] = runOwnedProcess{info: latest, sid: latestSID, identity: identity}
			t.rememberGroup(latest, latestSID)
			t.rememberSession(latest, latestSID)
			changed = true
		}
	}

	for key := range t.groups {
		found := false
		for _, info := range current {
			if info.pgid == key.pgid {
				if sid, sidErr := unix.Getsid(info.pid); sidErr == nil && sid == key.sid {
					found = true
					break
				}
			}
		}
		if !found {
			delete(t.groups, key)
		}
	}
	for sid := range t.sessions {
		found := false
		for _, info := range current {
			if currentSID, sidErr := unix.Getsid(info.pid); sidErr == nil && currentSID == sid {
				found = true
				break
			}
		}
		if !found {
			delete(t.sessions, sid)
		}
	}
	return observeErr
}

func (t *runOwnedProcessTree) descendantCandidates(current map[int]unixProcessInfo) map[int]bool {
	children := make(map[int][]unixProcessInfo)
	for _, info := range current {
		children[info.ppid] = append(children[info.ppid], info)
	}
	owned := make(map[int]bool, len(t.known))
	queue := make([]int, 0, len(t.known))
	for pid, process := range t.known {
		if info, ok := current[pid]; ok && info.start == process.info.start {
			owned[pid] = true
			queue = append(queue, pid)
		}
	}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, child := range children[parent] {
			if owned[child.pid] {
				continue
			}
			owned[child.pid] = true
			queue = append(queue, child.pid)
		}
	}
	return owned
}

func (t *runOwnedProcessTree) belongsToRun(info unixProcessInfo) bool {
	seen := make(map[int]struct{})
	for info.pid > 1 {
		if known, ok := t.known[info.pid]; ok && known.info.start == info.start {
			return true
		}
		if info.pid == t.rootPID && info.start == t.rootStart {
			return true
		}
		if _, ok := seen[info.pid]; ok {
			return false
		}
		seen[info.pid] = struct{}{}
		parent, err := readUnixProcessInfo(info.ppid)
		if err != nil || parent.zombie {
			return false
		}
		child, err := readUnixProcessInfo(info.pid)
		if err != nil || child.start != info.start || child.ppid != parent.pid {
			return false
		}
		if known, ok := t.known[parent.pid]; ok && known.info.start == parent.start {
			return true
		}
		info = parent
	}
	return false
}

func (t *runOwnedProcessTree) belongsToOwnedGroup(info unixProcessInfo, sid int) bool {
	leaderStart, ok := t.groups[runProcessGroupKey{pgid: info.pgid, sid: sid}]
	if !ok {
		return false
	}
	leader, err := readUnixProcessInfo(info.pgid)
	if piProcessMissing(info.pgid, err) {
		return true // A live member still pins the original kernel process group.
	}
	if err != nil || leader.pid != info.pgid || leader.pgid != info.pgid || leader.start != leaderStart {
		return false
	}
	if leader.zombie {
		return true
	}
	leaderSID, err := unix.Getsid(info.pgid)
	return err == nil && leaderSID == sid
}

func (t *runOwnedProcessTree) belongsToOwnedSession(sid int) bool {
	if sid == t.rootSID {
		return false
	}
	leaderStart, ok := t.sessions[sid]
	if !ok {
		return false
	}
	leader, err := readUnixProcessInfo(sid)
	if piProcessMissing(sid, err) {
		return true // A live member still pins the original session.
	}
	if err != nil || leader.pid != sid {
		return false
	}
	currentSID, err := unix.Getsid(sid)
	return err == nil && currentSID == sid && leader.start == leaderStart
}

func (t *runOwnedProcessTree) rememberGroup(info unixProcessInfo, sid int) {
	var leader unixProcessInfo
	var err error
	if info.pid == info.pgid {
		leader = info
	} else {
		leader, err = readUnixProcessInfo(info.pgid)
	}
	if err != nil || leader.zombie || leader.pid != info.pgid || leader.pgid != info.pgid {
		return
	}
	owned, ok := t.known[leader.pid]
	if !ok || owned.info.start != leader.start {
		return
	}
	leaderSID, err := unix.Getsid(leader.pid)
	if err == nil && leaderSID == sid {
		t.groups[runProcessGroupKey{pgid: info.pgid, sid: sid}] = leader.start
	}
}

func (t *runOwnedProcessTree) rememberSession(info unixProcessInfo, sid int) {
	if sid == t.rootSID {
		return
	}
	leader, err := readUnixProcessInfo(sid)
	if info.pid == sid {
		leader, err = info, nil
	}
	if err != nil || leader.zombie || leader.pid != sid {
		return
	}
	owned, ok := t.known[leader.pid]
	if !ok || owned.info.start != leader.start {
		return
	}
	currentSID, err := unix.Getsid(sid)
	if err == nil && currentSID == sid {
		t.sessions[sid] = leader.start
	}
}

func (t *runOwnedProcessTree) signal(sig syscall.Signal) error {
	var result error
	for pid, process := range t.known {
		if err := process.identity.signal(sig); err != nil && !piProcessMissing(pid, err) {
			result = errors.Join(result, fmt.Errorf("signal owned process %d (pgid=%d sid=%d): %w", pid, process.info.pgid, process.sid, err))
		}
	}
	return result
}

func (t *runOwnedProcessTree) remaining() ([]int, error) {
	var remaining []int
	for pid, process := range t.known {
		info, err := readUnixProcessInfo(pid)
		if piProcessMissing(pid, err) || (err == nil && (info.zombie || info.start != process.info.start)) {
			continue
		}
		if err != nil {
			return remaining, fmt.Errorf("inspect owned process %d: %w", pid, err)
		}
		remaining = append(remaining, pid)
	}
	return remaining, nil
}

func (t *runOwnedProcessTree) finish() error {
	t.stopOnce.Do(func() { close(t.stop) })
	<-t.done
	t.mu.Lock()
	defer t.mu.Unlock()
	defer func() {
		for _, process := range t.known {
			process.identity.close()
		}
	}()

	var lastObserveErr error
	if err := t.snapshotLocked(true); err != nil {
		lastObserveErr = err
	}
	signalErr := t.signal(syscall.SIGTERM)
	termDeadline := time.Now().Add(runProcessTreeTERMGrace)
	for time.Now().Before(termDeadline) {
		if err := t.snapshotLocked(true); err != nil {
			lastObserveErr = err
		} else {
			lastObserveErr = nil
		}
		remaining, err := t.remaining()
		if err != nil {
			lastObserveErr = err
		} else if len(remaining) == 0 && lastObserveErr == nil {
			return nil
		}
		signalErr = errors.Join(signalErr, t.signal(syscall.SIGTERM))
		time.Sleep(runProcessTreeCleanupObserveInterval)
	}

	if err := t.snapshotLocked(true); err != nil {
		lastObserveErr = err
	} else {
		lastObserveErr = nil
	}
	signalErr = errors.Join(signalErr, t.signal(syscall.SIGKILL))
	killDeadline := time.Now().Add(runProcessTreeKillGrace)
	for {
		if err := t.snapshotLocked(true); err != nil {
			lastObserveErr = err
		} else {
			lastObserveErr = nil
		}
		remaining, err := t.remaining()
		if err != nil {
			lastObserveErr = errors.Join(lastObserveErr, err)
		} else if len(remaining) == 0 {
			if lastObserveErr != nil {
				return errors.Join(lastObserveErr, signalErr)
			}
			return nil
		}
		if time.Now().After(killDeadline) {
			return errors.Join(lastObserveErr, signalErr, fmt.Errorf("owned processes still active after bounded cleanup: %v", remaining))
		}
		signalErr = errors.Join(signalErr, t.signal(syscall.SIGKILL))
		time.Sleep(runProcessTreeCleanupObserveInterval)
	}
}
