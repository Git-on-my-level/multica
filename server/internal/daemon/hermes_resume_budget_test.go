package daemon

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/multica-ai/multica/server/internal/daemon/execenv"
)

func TestGateHermesResumeToSessionBudget(t *testing.T) {
	t.Parallel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("drops prior session and marks continuity unavailable when over budget", func(t *testing.T) {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "state.db"), make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		task := Task{PriorSessionID: "local-old"}
		taskCtx := execenv.TaskContextForEnv{PriorSessionResumed: true}

		gateHermesResumeToSessionBudget(&task, &taskCtx, "hermes", home, 2048, logger)

		if task.PriorSessionID != "" {
			t.Fatalf("PriorSessionID = %q, want empty", task.PriorSessionID)
		}
		if taskCtx.PriorSessionResumed {
			t.Fatal("PriorSessionResumed = true, want false")
		}
		if !task.PriorSessionResumeUnavailable || !taskCtx.PriorSessionResumeUnavailable {
			t.Fatal("expected PriorSessionResumeUnavailable set on both task and taskCtx")
		}
		if _, err := os.Stat(filepath.Join(home, "state.db")); !os.IsNotExist(err) {
			t.Fatalf("expected state.db rotated, stat err = %v", err)
		}
	})

	t.Run("preserves session when RequireSameSession is set", func(t *testing.T) {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "state.db"), make([]byte, 4096), 0o600); err != nil {
			t.Fatal(err)
		}
		task := Task{PriorSessionID: "local-old", RequireSameSession: true}
		taskCtx := execenv.TaskContextForEnv{PriorSessionResumed: true}

		gateHermesResumeToSessionBudget(&task, &taskCtx, "hermes", home, 2048, logger)

		if task.PriorSessionID != "local-old" {
			t.Fatalf("PriorSessionID = %q, want local-old", task.PriorSessionID)
		}
		if _, err := os.Stat(filepath.Join(home, "state.db")); err != nil {
			t.Fatalf("expected state.db untouched under RequireSameSession: %v", err)
		}
	})

	t.Run("preserves session when under budget", func(t *testing.T) {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "state.db"), make([]byte, 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		task := Task{PriorSessionID: "local-old"}
		taskCtx := execenv.TaskContextForEnv{PriorSessionResumed: true}

		gateHermesResumeToSessionBudget(&task, &taskCtx, "hermes", home, 2048, logger)

		if task.PriorSessionID != "local-old" {
			t.Fatalf("PriorSessionID = %q, want local-old", task.PriorSessionID)
		}
		if !taskCtx.PriorSessionResumed {
			t.Fatal("PriorSessionResumed = false, want true")
		}
	})
}

func TestNonNegativeInt64FromEnv(t *testing.T) {
	t.Setenv("TEST_HERMES_MAX_BYTES", "")
	v, err := nonNegativeInt64FromEnv("TEST_HERMES_MAX_BYTES", 123)
	if err != nil || v != 123 {
		t.Fatalf("empty env: got %d, %v; want 123, nil", v, err)
	}

	t.Setenv("TEST_HERMES_MAX_BYTES", "2097152")
	v, err = nonNegativeInt64FromEnv("TEST_HERMES_MAX_BYTES", 0)
	if err != nil || v != 2097152 {
		t.Fatalf("valid env: got %d, %v; want 2097152, nil", v, err)
	}

	t.Setenv("TEST_HERMES_MAX_BYTES", "-1")
	if _, err := nonNegativeInt64FromEnv("TEST_HERMES_MAX_BYTES", 0); err == nil {
		t.Fatal("negative env: expected error")
	}

	t.Setenv("TEST_HERMES_MAX_BYTES", "not-a-number")
	if _, err := nonNegativeInt64FromEnv("TEST_HERMES_MAX_BYTES", 0); err == nil {
		t.Fatal("invalid env: expected error")
	}
}
