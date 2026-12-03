//go:build linux

package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	hermesWrapperFixtureEnv    = "MULTICA_TEST_HERMES_WRAPPER"
	hermesGatewayFixtureEnv    = "MULTICA_TEST_HERMES_GATEWAY"
	hermesDescendantFixtureEnv = "MULTICA_TEST_HERMES_DESCENDANT"
	hermesFixtureModeEnv       = "MULTICA_TEST_HERMES_MODE"
)

// TestHermesGatewayWrapperFixture creates the same ownership shape as Hermes
// ACP: a short-lived wrapper starts a provider in a new session and then exits.
func TestHermesGatewayWrapperFixture(t *testing.T) {
	dir := os.Getenv(hermesWrapperFixtureEnv)
	if dir == "" {
		t.Skip("Hermes gateway wrapper fixture")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHermesGatewayProcessFixture$")
	cmd.Env = append(os.Environ(), hermesGatewayFixtureEnv+"="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	switch os.Getenv(hermesFixtureModeEnv) {
	case "failure":
		os.Exit(1)
	case "cancel":
		time.Sleep(30 * time.Second)
	}
}

// TestHermesGatewayProcessFixture is the detached provider. Its own descendant
// proves that cleanup targets the whole provider group, not just its leader.
func TestHermesGatewayProcessFixture(t *testing.T) {
	dir := os.Getenv(hermesGatewayFixtureEnv)
	if dir == "" {
		t.Skip("Hermes gateway process fixture")
	}
	if os.Getenv(hermesFixtureModeEnv) == "cancel" {
		signal.Ignore(syscall.SIGTERM)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestHermesGatewayDescendantFixture$")
	child.Env = append(os.Environ(), hermesDescendantFixtureEnv+"=1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	ready := fmt.Sprintf("%d %d", os.Getpid(), child.Process.Pid)
	if err := os.WriteFile(filepath.Join(dir, "ready.pending"), []byte(ready), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "ready.pending"), filepath.Join(dir, "ready")); err != nil {
		t.Fatal(err)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestHermesGatewayDescendantFixture(t *testing.T) {
	if os.Getenv(hermesDescendantFixtureEnv) == "" {
		t.Skip("Hermes gateway descendant fixture")
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestStopHermesTaskGatewayReapsDetachedProvider(t *testing.T) {
	t.Run("normal completion", func(t *testing.T) {
		gateway := startHermesGatewayFixture(t, "normal")
		err := stopHermesGatewayFixture(t, gateway, 0)
		if err != nil {
			t.Fatal(err)
		}
		gateway.requireGone(t)
	})

	t.Run("failure", func(t *testing.T) {
		gateway := startHermesGatewayFixture(t, "failure")
		if err := stopHermesGatewayFixture(t, gateway, 1); err == nil {
			t.Fatal("the failed CLI stop must remain visible after fallback cleanup")
		}
		gateway.requireGone(t)
	})

	t.Run("cancellation", func(t *testing.T) {
		gateway := startHermesGatewayFixture(t, "cancel")
		if err := stopHermesGatewayFixture(t, gateway, 0); err != nil {
			t.Fatal(err)
		}
		gateway.requireGone(t)
	})

	t.Run("active inverse control", func(t *testing.T) {
		terminal := startHermesGatewayFixture(t, "normal")
		active := startHermesGatewayFixture(t, "normal")
		if err := stopHermesGatewayFixture(t, terminal, 0); err != nil {
			t.Fatal(err)
		}
		terminal.requireGone(t)
		if err := syscall.Kill(-active.pid, 0); err != nil {
			t.Fatalf("active inverse-control group was signalled: %v", err)
		}
	})

	t.Run("PID reuse fence", func(t *testing.T) {
		gateway := startHermesGatewayFixture(t, "normal")
		gateway.start++
		gateway.writeRecord(t)
		if err := stopHermesGatewayFixture(t, gateway, 0); err == nil || !strings.Contains(err.Error(), "recorded process") {
			t.Fatalf("incarnation mismatch = %v, want refusal", err)
		}
		if err := syscall.Kill(-gateway.pid, 0); err != nil {
			t.Fatalf("a mismatched process incarnation was signalled: %v", err)
		}
	})
}

type hermesGatewayFixture struct {
	home  string
	pid   int
	start uint64
}

func startHermesGatewayFixture(t *testing.T, mode string) hermesGatewayFixture {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHermesGatewayWrapperFixture$")
	cmd.Env = append(os.Environ(),
		hermesWrapperFixtureEnv+"="+home,
		hermesFixtureModeEnv+"="+mode,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var gatewayPID int
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(home, "ready"))
		if err == nil {
			fields := strings.Fields(string(data))
			if len(fields) == 2 {
				gatewayPID, err = strconv.Atoi(fields[0])
				if err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		if !errors.Is(err, os.ErrNotExist) && err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			t.Fatalf("detached provider did not become ready; wrapper stderr: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-gatewayPID, syscall.SIGKILL)
	})
	switch mode {
	case "normal":
		if err := cmd.Wait(); err != nil {
			t.Fatalf("normal wrapper: %v; stderr: %s", err, stderr.String())
		}
	case "failure":
		if err := cmd.Wait(); err == nil {
			t.Fatal("failure wrapper exited successfully")
		}
	case "cancel":
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Fatal("cancelled wrapper exited successfully")
		}
	}
	process, err := readUnixProcessInfo(gatewayPID)
	if err != nil {
		t.Fatal(err)
	}
	if process.pgid != gatewayPID {
		t.Fatalf("provider PGID = %d, want detached group %d", process.pgid, gatewayPID)
	}
	gateway := hermesGatewayFixture{home: home, pid: gatewayPID, start: process.start}
	gateway.writeRecord(t)
	return gateway
}

func (g hermesGatewayFixture) writeRecord(t *testing.T) {
	t.Helper()
	data, err := json.Marshal(hermesGatewayPIDRecord{
		Kind: "hermes-gateway", PID: g.pid, StartTime: g.start, HermesHome: g.home,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.home, "gateway.pid"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stopHermesGatewayFixture(t *testing.T, gateway hermesGatewayFixture, stopExit int) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hermes")
	writeTestExecutable(t, path, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$RECORD\"\nexit \"$STOP_EXIT\"\n"))
	return StopHermesTaskGateway(Config{
		ExecutablePath: path,
		Logger:         slog.Default(),
		Env: map[string]string{
			"HERMES_HOME": gateway.home,
			"RECORD":      filepath.Join(gateway.home, "stop-args"),
			"STOP_EXIT":   strconv.Itoa(stopExit),
		},
	}, gateway.home)
}

func (g hermesGatewayFixture) requireGone(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		processes, err := listUnixProcessInfos()
		if err != nil {
			t.Fatal(err)
		}
		live := false
		for _, process := range processes {
			if process.pgid == g.pid && !process.zombie {
				live = true
				break
			}
		}
		if !live {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("provider group %d survived its wrapper and bounded cleanup", g.pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
