package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
)

type cleanupFailureReportBackend struct{}

func (cleanupFailureReportBackend) Execute(ctx context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	agent.ReportRunProcessCleanupFailure(ctx, errors.New("owned group survived bounded cleanup"))
	messages := make(chan agent.Message)
	close(messages)
	results := make(chan agent.Result, 1)
	results <- agent.Result{Status: "completed"}
	return &agent.Session{Messages: messages, Result: results}, nil
}

func TestExecuteAndDrain_ReportsUnconfirmedRunProcessCleanup(t *testing.T) {
	d, _ := newTranscriptRecorder(t)
	result, _, err := d.executeAndDrain(context.Background(), cleanupFailureReportBackend{}, "p", agent.ExecOptions{}, slog.Default(), "task-cleanup", "", new(atomic.Int32))
	if err != nil {
		t.Fatalf("executeAndDrain: %v", err)
	}
	if result.Status != "cleanup_unconfirmed" {
		t.Fatalf("status = %q, want cleanup_unconfirmed", result.Status)
	}
	if !strings.Contains(result.Error, "owned group survived bounded cleanup") {
		t.Fatalf("cleanup diagnostic = %q", result.Error)
	}
	if !d.cleanupUnconfirmed.Load() {
		t.Fatal("daemon did not record the cleanup failure")
	}
}

type pendingProcessCleanupBackend struct {
	started chan struct{}
	release func()
}

func (b *pendingProcessCleanupBackend) Execute(ctx context.Context, _ string, _ agent.ExecOptions) (*agent.Session, error) {
	b.release = agent.TrackRunProcessCleanup(ctx)
	close(b.started)
	messages := make(chan agent.Message)
	close(messages)
	return &agent.Session{Messages: messages, Result: make(chan agent.Result)}, nil
}

func TestExecuteAndDrain_WaitsForRunProcessCleanupOnCancellation(t *testing.T) {
	d, _ := newTranscriptRecorder(t)
	backend := &pendingProcessCleanupBackend{started: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct {
		result agent.Result
		err    error
	}, 1)
	go func() {
		result, _, err := d.executeAndDrain(ctx, backend, "p", agent.ExecOptions{}, slog.Default(), "task-cleanup-wait", "", new(atomic.Int32))
		done <- struct {
			result agent.Result
			err    error
		}{result: result, err: err}
	}()
	<-backend.started
	cancel()
	select {
	case got := <-done:
		t.Fatalf("executeAndDrain returned before process cleanup: result=%+v err=%v", got.result, got.err)
	case <-time.After(50 * time.Millisecond):
	}

	backend.release()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("executeAndDrain: %v", got.err)
		}
		if got.result.Status != "cancelled" {
			t.Fatalf("status = %q, want cancelled", got.result.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("executeAndDrain did not return after process cleanup completed")
	}
}
