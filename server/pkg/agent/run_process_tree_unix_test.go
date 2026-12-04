//go:build linux || darwin

package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	runTreeFixtureRole = "MULTICA_TEST_RUN_TREE_ROLE"
	runTreeFixtureDir  = "MULTICA_TEST_RUN_TREE_DIR"
	runTreeFixtureMode = "MULTICA_TEST_RUN_TREE_MODE"
	runTreeFixtureGate = "MULTICA_TEST_RUN_TREE_GATE"
)

type runTreeFixturePIDs struct {
	Prepush   int `json:"prepush"`
	Emulator  int `json:"emulator"`
	Firestore int `json:"firestore"`
}

// TestRunOwnedProcessTreeFixture is a helper process used by the ownership
// regressions below. The wrapper exits while a separate pre-push group and a
// Firestore-like session remain alive.
func TestRunOwnedProcessTreeFixture(t *testing.T) {
	role := os.Getenv(runTreeFixtureRole)
	if role == "" {
		t.Skip("run-owned process fixture")
	}
	dir := os.Getenv(runTreeFixtureDir)
	if dir == "" {
		runTreeFixtureExit(2, "fixture directory is empty")
	}
	switch role {
	case "fast-wrapper":
		child := runTreeFixtureCommand("firestore", dir)
		if err := child.Start(); err != nil {
			runTreeFixtureExit(2, "start detached fixture: %v", err)
		}
		waitRunTreeFixtureFile(filepath.Join(dir, "firestore-ready"))
		if err := writeRunTreeFixtureFile(filepath.Join(dir, "detached-ready"), strconv.Itoa(child.Process.Pid)); err != nil {
			runTreeFixtureExit(2, "write detached readiness: %v", err)
		}
		return
	case "wrapper":
		child := runTreeFixtureCommand("pre-push", dir)
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			runTreeFixtureExit(2, "start pre-push fixture: %v", err)
		}
		waitRunTreeFixtureFile(filepath.Join(dir, "pre-push-ready"))
		prepushPID, err := waitRunTreeFixturePID(filepath.Join(dir, "pre-push-ready"))
		if err != nil {
			runTreeFixtureExit(2, "read pre-push pid: %v", err)
		}
		emulatorPID, err := waitRunTreeFixturePID(filepath.Join(dir, "emulator-ready"))
		if err != nil {
			runTreeFixtureExit(2, "read emulator pid: %v", err)
		}
		firestorePID, err := waitRunTreeFixturePID(filepath.Join(dir, "firestore-ready"))
		if err != nil {
			runTreeFixtureExit(2, "read Firestore pid: %v", err)
		}
		pids := runTreeFixturePIDs{Prepush: prepushPID, Emulator: emulatorPID, Firestore: firestorePID}
		if err := writeRunTreeFixtureJSON(filepath.Join(dir, "wrapper-ready"), pids); err != nil {
			runTreeFixtureExit(2, "write wrapper readiness: %v", err)
		}
		mode := os.Getenv(runTreeFixtureMode)
		if mode == "wrapper" {
			time.Sleep(350 * time.Millisecond)
			return
		}
		if mode == "cancel" {
			blockRunTreeFixture()
		}
		waitRunTreeFixtureFile(os.Getenv(runTreeFixtureGate))
		if mode == "failure" {
			runTreeFixtureExit(1, "fixture failure")
		}
		return
	case "pre-push":
		child := runTreeFixtureCommand("emulator", dir)
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			runTreeFixtureExit(2, "start emulator fixture: %v", err)
		}
		waitRunTreeFixtureFile(filepath.Join(dir, "emulator-ready"))
		if err := writeRunTreeFixtureFile(filepath.Join(dir, "pre-push-ready"), strconv.Itoa(os.Getpid())); err != nil {
			runTreeFixtureExit(2, "write pre-push readiness: %v", err)
		}
		blockRunTreeFixture()
	case "emulator":
		signal.Ignore(syscall.SIGTERM)
		child := runTreeFixtureCommand("firestore", dir)
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			runTreeFixtureExit(2, "start Firestore fixture: %v", err)
		}
		if err := writeRunTreeFixtureFile(filepath.Join(dir, "firestore-ready"), strconv.Itoa(child.Process.Pid)); err != nil {
			runTreeFixtureExit(2, "write Firestore readiness: %v", err)
		}
		if err := writeRunTreeFixtureFile(filepath.Join(dir, "emulator-ready"), strconv.Itoa(os.Getpid())); err != nil {
			runTreeFixtureExit(2, "write emulator readiness: %v", err)
		}
		blockRunTreeFixture()
	case "firestore", "unrelated":
		if err := writeRunTreeFixtureFile(filepath.Join(dir, role+"-ready"), strconv.Itoa(os.Getpid())); err != nil {
			runTreeFixtureExit(2, "write %s readiness: %v", role, err)
		}
		blockRunTreeFixture()
	default:
		runTreeFixtureExit(2, "unknown fixture role %q", role)
	}
}

func TestRunOwnedProcessTreeReapsDetachedGroupsAtTerminalState(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
	}{
		{name: "normal completion", mode: "normal"},
		{name: "failure", mode: "failure"},
		{name: "cancellation", mode: "cancel"},
		{name: "wrapper exit", mode: "wrapper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, pids, starts, rootSID, dir := startRunOwnedFixture(t, tc.mode)
			assertRunFixtureGroups(t, cmd.Process.Pid, rootSID, pids)
			switch tc.mode {
			case "normal", "failure":
				if err := writeRunTreeFixtureFile(filepath.Join(dir, "finish"), "done"); err != nil {
					t.Fatal(err)
				}
				err := cmd.Wait()
				if tc.mode == "normal" && err != nil {
					t.Fatalf("normal wrapper exit: %v", err)
				}
				if tc.mode == "failure" && err == nil {
					t.Fatal("failure wrapper exited successfully")
				}
			case "cancel":
				signalProcessGroup(cmd, syscall.SIGTERM)
				if err := cmd.Wait(); err == nil {
					t.Fatal("cancelled wrapper exited successfully")
				}
			case "wrapper":
				if err := cmd.Wait(); err != nil {
					t.Fatalf("wrapper exit: %v", err)
				}
			}

			started := time.Now()
			if err := releaseProcessGroup(cmd); err != nil {
				t.Fatalf("release process ownership: %v", err)
			}
			if elapsed := time.Since(started); elapsed > runProcessTreeTERMGrace+runProcessTreeKillGrace+time.Second {
				t.Fatalf("cleanup exceeded its bounded interval: %s", elapsed)
			}
			for pid, start := range starts {
				waitRunOwnedIdentityGone(t, pid, start)
			}
		})
	}
}

func TestRunOwnedProcessTreePreservesActiveTaskAndUnrelatedProcess(t *testing.T) {
	cmd, pids, starts, rootSID, _ := startRunOwnedFixture(t, "cancel")
	assertRunFixtureGroups(t, cmd.Process.Pid, rootSID, pids)

	unrelatedDir := t.TempDir()
	unrelated := exec.Command(os.Args[0], "-test.run=^TestRunOwnedProcessTreeFixture$")
	unrelated.Env = append(os.Environ(), runTreeFixtureRole+"=unrelated", runTreeFixtureDir+"="+unrelatedDir)
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if unrelated.ProcessState == nil {
			_ = unrelated.Process.Kill()
			_ = unrelated.Wait()
		}
	})
	unrelatedPID, err := waitRunTreeFixturePID(filepath.Join(unrelatedDir, "unrelated-ready"))
	if err != nil {
		t.Fatal(err)
	}
	unrelatedInfo, err := readCursorUnixProcessInfo(unrelatedPID)
	if err != nil {
		t.Fatal(err)
	}

	for pid, start := range starts {
		assertRunOwnedIdentityAlive(t, pid, start)
	}
	// The owner remains active through these checks. The inverse control is that
	// the watcher records ownership without signalling any run-owned process.
	// Ownership observation alone must not signal any descendant while the
	// wrapper remains active.
	assertRunOwnedIdentityAlive(t, unrelatedPID, unrelatedInfo.start)

	// Establish a terminal boundary and use the normal bounded release path.
	_ = cmd.Process.Kill()
	if err := cmd.Wait(); err == nil {
		t.Fatal("killed active wrapper exited successfully")
	}
	if err := releaseProcessGroup(cmd); err != nil {
		t.Fatalf("terminal cleanup: %v", err)
	}
	for pid, start := range starts {
		waitRunOwnedIdentityGone(t, pid, start)
	}
	assertRunOwnedIdentityAlive(t, unrelatedPID, unrelatedInfo.start)
}

func TestRunOwnedProcessTreeRegistersFastExit(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fast-exit command: %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		_ = releaseProcessGroup(cmd)
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		info, readErr := readCursorUnixProcessInfo(cmd.Process.Pid)
		if readErr == nil && info.zombie {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	info, err := readCursorUnixProcessInfo(cmd.Process.Pid)
	if err != nil || !info.zombie {
		t.Fatalf("fast-exit command did not exit before ownership registration: info=%+v err=%v", info, err)
	}
	if err := registerRunOwnedProcessTree(cmd, slog.Default()); err != nil {
		t.Fatalf("register completed direct child: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for fast-exit command: %v", err)
	}
	if err := releaseProcessGroup(cmd); err != nil {
		t.Fatalf("release fast-exit command: %v", err)
	}
}

func TestRunOwnedProcessTreeRejectsDetachedChildAfterRootExitsBeforeRegistration(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunOwnedProcessTreeFixture$")
	cmd.Env = append(os.Environ(), runTreeFixtureRole+"=fast-wrapper", runTreeFixtureDir+"="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var detachedPID int
	var detachedStart uint64
	t.Cleanup(func() {
		if detachedPID > 0 && detachedStart != 0 {
			info, err := readCursorUnixProcessInfo(detachedPID)
			if err == nil && info.start == detachedStart && !info.zombie {
				if process, findErr := os.FindProcess(detachedPID); findErr == nil {
					_ = process.Kill()
				}
			}
		}
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		_ = releaseProcessGroup(cmd)
	})

	pid, err := waitRunTreeFixturePID(filepath.Join(dir, "detached-ready"))
	if err != nil {
		t.Fatal(err)
	}
	detachedPID = pid
	detachedInfo, err := readCursorUnixProcessInfo(pid)
	if err != nil || detachedInfo.zombie {
		t.Fatalf("detached fixture is not live: info=%+v err=%v", detachedInfo, err)
	}
	detachedStart = detachedInfo.start

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rootInfo, readErr := readCursorUnixProcessInfo(cmd.Process.Pid)
		if readErr == nil && rootInfo.zombie {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rootInfo, err := readCursorUnixProcessInfo(cmd.Process.Pid)
	if err != nil || !rootInfo.zombie {
		t.Fatalf("wrapper did not exit before registration: info=%+v err=%v", rootInfo, err)
	}
	if err := registerRunOwnedProcessTree(cmd, slog.Default()); err == nil {
		t.Fatal("registration accepted a detached child after the wrapper exited")
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait for exited wrapper: %v", err)
	}
	assertRunOwnedIdentityAlive(t, detachedPID, detachedStart)

	process, err := os.FindProcess(detachedPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatalf("kill detached test fixture: %v", err)
	}
	waitRunOwnedIdentityGone(t, detachedPID, detachedStart)
}

func startRunOwnedFixture(t *testing.T, mode string) (*exec.Cmd, runTreeFixturePIDs, map[int]uint64, int, string) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunOwnedProcessTreeFixture$")
	cmd.Env = append(os.Environ(),
		runTreeFixtureRole+"=wrapper",
		runTreeFixtureDir+"="+dir,
		runTreeFixtureMode+"="+mode,
		runTreeFixtureGate+"="+filepath.Join(dir, "finish"),
	)
	configureProcessGroup(cmd)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := startOwnedProcessTree(cmd, logger); err != nil {
		t.Fatalf("start fixture: %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		_ = releaseProcessGroup(cmd)
	})
	rootSID, err := unix.Getsid(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	pids, err := waitRunTreeFixturePIDs(filepath.Join(dir, "wrapper-ready"))
	if err != nil {
		t.Fatal(err)
	}
	waitRunOwnedFixtureObserved(t, cmd, pids)
	starts := make(map[int]uint64)
	for _, pid := range []int{pids.Prepush, pids.Emulator, pids.Firestore} {
		info, err := readCursorUnixProcessInfo(pid)
		if err != nil || info.zombie {
			t.Fatalf("fixture process %d is not live: info=%+v err=%v", pid, info, err)
		}
		starts[pid] = info.start
	}
	return cmd, pids, starts, rootSID, dir
}

func waitRunOwnedFixtureObserved(t *testing.T, cmd *exec.Cmd, pids runTreeFixturePIDs) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	wanted := []int{pids.Prepush, pids.Emulator, pids.Firestore}
	for time.Now().Before(deadline) {
		runOwnedProcessTrees.Lock()
		tree := runOwnedProcessTrees.byCommand[cmd]
		runOwnedProcessTrees.Unlock()
		if tree != nil {
			tree.mu.Lock()
			observed := true
			for _, pid := range wanted {
				if _, ok := tree.known[pid]; !ok {
					observed = false
					break
				}
			}
			tree.mu.Unlock()
			if observed {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("run-owned process observer did not register fixture processes %v", wanted)
}

func assertRunFixtureGroups(t *testing.T, rootPID, rootSID int, pids runTreeFixturePIDs) {
	t.Helper()
	prepush, err := readCursorUnixProcessInfo(pids.Prepush)
	if err != nil {
		t.Fatal(err)
	}
	if prepush.pgid != pids.Prepush || prepush.pgid == rootPID {
		t.Fatalf("pre-push process group = %d; want its own group, separate from wrapper %d", prepush.pgid, rootPID)
	}
	if sid, err := unix.Getsid(pids.Prepush); err != nil || sid != rootSID {
		t.Fatalf("pre-push session = %d, err=%v; want wrapper session %d", sid, err, rootSID)
	}
	emulator, err := readCursorUnixProcessInfo(pids.Emulator)
	if err != nil {
		t.Fatal(err)
	}
	if emulator.pgid != pids.Emulator || emulator.pgid == prepush.pgid {
		t.Fatalf("emulator process group = %d; want its new session group %d", emulator.pgid, pids.Emulator)
	}
	if sid, err := unix.Getsid(pids.Emulator); err != nil || sid != pids.Emulator || sid == rootSID {
		t.Fatalf("emulator session = %d, err=%v; want detached session %d", sid, err, pids.Emulator)
	}
	firestore, err := readCursorUnixProcessInfo(pids.Firestore)
	if err != nil {
		t.Fatal(err)
	}
	if firestore.pgid != pids.Firestore {
		t.Fatalf("Firestore child group = %d; want its own group %d", firestore.pgid, pids.Firestore)
	}
	if sid, err := unix.Getsid(pids.Firestore); err != nil || sid != pids.Emulator {
		t.Fatalf("Firestore child session = %d, err=%v; want emulator session %d", sid, err, pids.Emulator)
	}
}

func runTreeFixtureCommand(role, dir string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunOwnedProcessTreeFixture$")
	cmd.Env = append(os.Environ(), runTreeFixtureRole+"="+role, runTreeFixtureDir+"="+dir)
	return cmd
}

func waitRunTreeFixturePIDs(path string) (runTreeFixturePIDs, error) {
	var pids runTreeFixturePIDs
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := readRunTreeFixtureJSON(path, &pids); err == nil {
			return pids, nil
		} else if !os.IsNotExist(err) {
			return pids, err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return pids, fmt.Errorf("timed out waiting for fixture readiness file %s", path)
}

func waitRunTreeFixturePID(path string) (int, error) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			return strconv.Atoi(string(data))
		} else if !os.IsNotExist(err) {
			return 0, err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return 0, fmt.Errorf("timed out waiting for fixture readiness file %s", path)
}

func waitRunTreeFixtureFile(path string) {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	runTreeFixtureExit(2, "timed out waiting for %s", path)
}

func writeRunTreeFixtureJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeRunTreeFixtureFile(path, string(data))
}

func readRunTreeFixtureJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func writeRunTreeFixtureFile(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o600)
}

func blockRunTreeFixture() {
	for {
		time.Sleep(time.Hour)
	}
}

func runTreeFixtureExit(code int, format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(code)
}

func assertRunOwnedIdentityAlive(t *testing.T, pid int, start uint64) {
	t.Helper()
	info, err := readCursorUnixProcessInfo(pid)
	if err != nil || info.start != start || info.zombie {
		t.Fatalf("owned process identity %d/%d is not alive: info=%+v err=%v", pid, start, info, err)
	}
}

func waitRunOwnedIdentityGone(t *testing.T, pid int, start uint64) {
	t.Helper()
	deadline := time.Now().Add(runProcessTreeKillGrace)
	for time.Now().Before(deadline) {
		info, err := readCursorUnixProcessInfo(pid)
		if piProcessMissing(pid, err) || (err == nil && (info.zombie || info.start != start)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	info, err := readCursorUnixProcessInfo(pid)
	t.Fatalf("owned process identity %d/%d survived cleanup: info=%+v err=%v", pid, start, info, err)
}
