package execenv

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareCodexHome_SyncsHooksJSON(t *testing.T) {
	sharedHome := t.TempDir()
	t.Setenv("CODEX_HOME", sharedHome)

	taskHome := filepath.Join(t.TempDir(), "codex-home")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	v1 := `{"hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"echo v1"}]}]}}`
	srcHooks := filepath.Join(sharedHome, "hooks.json")
	if err := os.WriteFile(srcHooks, []byte(v1), 0o600); err != nil {
		t.Fatalf("write shared hooks.json: %v", err)
	}

	opts := CodexHomeOptions{InheritUserHooks: true}
	if err := prepareCodexHomeWithOpts(taskHome, opts, logger); err != nil {
		t.Fatalf("prepareCodexHome (seed): %v", err)
	}

	dstHooks := filepath.Join(taskHome, "hooks.json")
	got, err := os.ReadFile(dstHooks)
	if err != nil {
		t.Fatalf("read task hooks.json: %v", err)
	}
	if string(got) != v1 {
		t.Fatalf("task hooks.json = %q, want %q", string(got), v1)
	}
	fi, err := os.Lstat(dstHooks)
	if err != nil {
		t.Fatalf("lstat task hooks.json: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("expected isolated copy of hooks.json, not symlink")
	}

	// Updating shared hooks.json must refresh the task-local copy on reuse.
	v2 := `{"hooks":{"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"echo v2"}]}]}}`
	if err := os.WriteFile(srcHooks, []byte(v2), 0o600); err != nil {
		t.Fatalf("update shared hooks.json: %v", err)
	}
	if err := prepareCodexHomeWithOpts(taskHome, opts, logger); err != nil {
		t.Fatalf("prepareCodexHome (refresh): %v", err)
	}
	got, err = os.ReadFile(dstHooks)
	if err != nil {
		t.Fatalf("read refreshed task hooks.json: %v", err)
	}
	if string(got) != v2 {
		t.Fatalf("refreshed task hooks.json = %q, want %q", string(got), v2)
	}

	// Removing shared hooks.json must remove the stale task-local copy.
	if err := os.Remove(srcHooks); err != nil {
		t.Fatalf("remove shared hooks.json: %v", err)
	}
	if err := prepareCodexHomeWithOpts(taskHome, opts, logger); err != nil {
		t.Fatalf("prepareCodexHome (remove): %v", err)
	}
	if _, err := os.Lstat(dstHooks); !os.IsNotExist(err) {
		t.Fatalf("expected task hooks.json to be removed when shared source is deleted, stat err = %v", err)
	}
}

func TestPrepareCodexHome_SkipsAbsentHooksJSON(t *testing.T) {
	sharedHome := t.TempDir()
	t.Setenv("CODEX_HOME", sharedHome)

	taskHome := filepath.Join(t.TempDir(), "codex-home")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := prepareCodexHome(taskHome, logger); err != nil {
		t.Fatalf("prepareCodexHome: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(taskHome, "hooks.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no hooks.json when shared source is absent, stat err = %v", err)
	}
}
