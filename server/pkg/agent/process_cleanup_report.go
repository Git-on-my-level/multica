package agent

import (
	"context"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

const runProcessStartFailureWaitDelay = 5 * time.Second

type processCleanupReporterKey struct{}

type processCleanupReporter struct {
	report  func(error)
	mu      sync.Mutex
	active  int
	changed chan struct{}
}

var runProcessCleanupTickets = struct {
	sync.Mutex
	byCommand map[*exec.Cmd]processCleanupTicket
}{byCommand: make(map[*exec.Cmd]processCleanupTicket)}

type processCleanupTicket struct {
	ctx  context.Context
	done func()
}

// WithRunProcessCleanupReporter lets a task boundary receive cleanup failures
// and wait for registered process owners without making every backend
// duplicate result logic.
func WithRunProcessCleanupReporter(ctx context.Context, report func(error)) context.Context {
	if report == nil {
		return ctx
	}
	return context.WithValue(ctx, processCleanupReporterKey{}, &processCleanupReporter{
		report: report, changed: make(chan struct{}),
	})
}

// ReportRunProcessCleanupFailure forwards a failed owned-process cleanup to
// the daemon's task boundary, which records the run as cleanup_unconfirmed.
func ReportRunProcessCleanupFailure(cmdContext context.Context, err error) {
	if cmdContext == nil || err == nil {
		return
	}
	if reporter, ok := cmdContext.Value(processCleanupReporterKey{}).(*processCleanupReporter); ok {
		reporter.report(err)
	}
}

// TrackRunProcessCleanup marks a launched process tree as active until its
// platform owner has completed releaseProcessGroup. The returned function is
// safe to call more than once.
func TrackRunProcessCleanup(cmdContext context.Context) func() {
	if cmdContext == nil {
		return func() {}
	}
	reporter, ok := cmdContext.Value(processCleanupReporterKey{}).(*processCleanupReporter)
	if !ok {
		return func() {}
	}
	reporter.mu.Lock()
	reporter.active++
	reporter.notifyLocked()
	reporter.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			reporter.mu.Lock()
			reporter.active--
			reporter.notifyLocked()
			reporter.mu.Unlock()
		})
	}
}

// WaitForRunProcessCleanup waits until every process tree registered by this
// task has reached releaseProcessGroup, or returns when the bound expires.
func WaitForRunProcessCleanup(ctx context.Context, timeout time.Duration) error {
	if ctx == nil {
		return nil
	}
	reporter, ok := ctx.Value(processCleanupReporterKey{}).(*processCleanupReporter)
	if !ok {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		reporter.mu.Lock()
		if reporter.active == 0 {
			reporter.mu.Unlock()
			return nil
		}
		active, changed := reporter.active, reporter.changed
		reporter.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			reporter.mu.Lock()
			active = reporter.active
			reporter.mu.Unlock()
			if active == 0 {
				return nil
			}
			return fmt.Errorf("%d run-owned process cleanup(s) still active after %s", active, timeout)
		}
	}
}

func (r *processCleanupReporter) notifyLocked() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func bindRunProcessCleanupContext(cmd *exec.Cmd, cmdContext context.Context) {
	if cmd == nil || cmdContext == nil {
		return
	}
	if _, ok := cmdContext.Value(processCleanupReporterKey{}).(*processCleanupReporter); !ok {
		return
	}
	runProcessCleanupTickets.Lock()
	runProcessCleanupTickets.byCommand[cmd] = processCleanupTicket{ctx: cmdContext}
	runProcessCleanupTickets.Unlock()
}

func beginRunProcessCleanup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	runProcessCleanupTickets.Lock()
	ticket, ok := runProcessCleanupTickets.byCommand[cmd]
	if !ok || ticket.ctx == nil || ticket.done != nil {
		runProcessCleanupTickets.Unlock()
		return
	}
	ticket.done = TrackRunProcessCleanup(ticket.ctx)
	runProcessCleanupTickets.byCommand[cmd] = ticket
	runProcessCleanupTickets.Unlock()
}

func reportRunProcessCleanupFailure(cmd *exec.Cmd, err error) {
	if cmd == nil || err == nil {
		return
	}
	runProcessCleanupTickets.Lock()
	ticket := runProcessCleanupTickets.byCommand[cmd]
	runProcessCleanupTickets.Unlock()
	ReportRunProcessCleanupFailure(ticket.ctx, err)
}

func finishRunProcessCleanup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	runProcessCleanupTickets.Lock()
	ticket := runProcessCleanupTickets.byCommand[cmd]
	delete(runProcessCleanupTickets.byCommand, cmd)
	runProcessCleanupTickets.Unlock()
	if ticket.done != nil {
		ticket.done()
	}
}
