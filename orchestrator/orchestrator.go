// Package orchestrator wires the workspace registry (registry.Store) and
// TargetExecutor together into task lifecycle management: launching a
// task, sending follow-up input, tearing a task down, and the
// takeover/release handshake. See design spec §3, §4.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Loomux/server/internal/metrics"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

// ErrHumanTakeover is returned when an operation that would collide with
// an active human takeover (e.g. SendMessage) is attempted.
var ErrHumanTakeover = errors.New("orchestrator: task is under human takeover")

// ErrTaskInactive is returned when an operation is attempted against a
// task that has already completed or failed.
var ErrTaskInactive = errors.New("orchestrator: task is not active")

// ErrStatusChanged is returned when a status write lost its
// compare-and-set (LOOM-262): the task is no longer in the status the
// caller read before its wait or external call, because something else
// changed it meanwhile (a cancel; later, a human takeover). Nothing was
// written and the task is left as it is: the caller must not fail it,
// nor act on its pane as if the turn were still its own.
var ErrStatusChanged = errors.New("orchestrator: task status changed meanwhile")

// ErrTakenOver is returned when a turn ends because a person took its
// task over (LOOM-266, docs/design/tui-client-design.md "Taking over a
// running turn"): a takeover of a running task ends the wait on its turn
// at once, and a status write the turn makes after that loses its
// compare-and-set to the takeover. An error carrying it carries
// ErrStatusChanged too, so the task is left as the takeover made it:
// not failed, and nothing is typed into its pane. The turn's dispatch
// ends with error class taken_over; what the agent finishes reaches the
// conversation later, as late output.
var ErrTakenOver = errors.New("orchestrator: the task was taken over by a person")

// ErrInterrupted is the cancellation cause of a turn's context when the
// server is shutting down underneath it (LOOM-80). It is not the task's
// failure: the agent may well finish, and startup reconciliation
// (LOOM-82) can pick its task back up, so code that would fail a task on
// a cancelled context leaves it as it is when context.Cause is this.
var ErrInterrupted = errors.New("orchestrator: interrupted by server shutdown")

// ErrCancelled is the cancellation cause of a turn's context when the
// user cancels it (LOOM-99). Unlike ErrInterrupted it is the turn's end:
// its task is failed with class cancelled and its agent interrupted,
// the pane kept for inspection.
var ErrCancelled = errors.New("orchestrator: cancelled by the user")

// ProcessExitedError is what a CompletionDetector returns when the
// process a task's pane was running exits while it was waiting for a
// turn to complete (LOOM-71) — an agent CLI that isn't installed, or one
// that crashed. Output is the pane's final output (targets.PaneExit), so
// the failure can be reported in the process's own words ("codex:
// command not found") rather than as a missing pane. A TaskKindCommand
// task never gets this: its process exiting is its completion.
type ProcessExitedError struct {
	// Status is the exit status, -1 if the process was killed by a
	// signal.
	Status int
	Output string
}

func (e *ProcessExitedError) Error() string {
	return fmt.Sprintf("process exited with status %d", e.Status)
}

// TimeoutReason says which bound a timed-out turn hit (LOOM-76).
type TimeoutReason string

const (
	// TimeoutMaxTurnDuration: the turn ran longer than its agent-type's
	// maximum.
	TimeoutMaxTurnDuration TimeoutReason = "max_turn_duration"
	// TimeoutNoProgress: the agent's pane didn't change for its
	// agent-type's no-progress timeout while no completion signal came —
	// most likely blocked on a prompt.
	TimeoutNoProgress TimeoutReason = "no_progress"
)

// TurnTimeoutError is what a CompletionDetector returns when a turn hits
// one of its bounds (LOOM-76) rather than completing. The task's pane is
// still there: nothing about a timeout tears it down.
type TurnTimeoutError struct {
	Reason TimeoutReason
	Limit  time.Duration
}

func (e *TurnTimeoutError) Error() string {
	if e.Reason == TimeoutNoProgress {
		return fmt.Sprintf("no progress for %s with no completion signal (likely waiting on a prompt)", e.Limit)
	}
	return fmt.Sprintf("the turn ran past its %s limit", e.Limit)
}

// NeedsAttentionError is what a CompletionDetector returns when the
// agent stops at a prompt only a human can answer (LOOM-97) — an
// approval, a question, a trust dialog, a sign-in screen — instead of
// waiting out its no-progress timeout. The pane is untouched, still
// showing the prompt.
type NeedsAttentionError struct {
	Attention *registry.Attention
}

func (e *NeedsAttentionError) Error() string {
	return fmt.Sprintf("the agent is waiting on a %s prompt", e.Attention.Kind)
}

// CompactionLoopError is what a CompletionDetector returns when the agent
// keeps compacting its context within one turn (LOOM-109): its context
// refills as fast as it compacts, so the turn would run until its time
// bound without finishing.
type CompactionLoopError struct {
	Count  int
	Within time.Duration
}

func (e *CompactionLoopError) Error() string {
	return fmt.Sprintf("the agent compacted its context %d times in %s without finishing the turn", e.Count, e.Within.Round(time.Second))
}

type settleKey struct{}

// WithSettle asks the CompletionDetector to also treat the agent's pane
// going unchanged for d as the end of the turn (LOOM-97): a turn the
// user ended by denying a permission or cancelling a question finishes
// without the agent's completion signal. Zero means not.
func WithSettle(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, settleKey{}, d)
}

// SettleFrom is the WithSettle duration on ctx, or zero.
func SettleFrom(ctx context.Context) time.Duration {
	d, _ := ctx.Value(settleKey{}).(time.Duration)
	return d
}

// CompletionDetector learns when a task's current turn is done. The real
// tiered strategy (native hooks / self-report / idle heuristic, design
// spec §5) is a separate concern (LOOM-6) — this seam exists so
// orchestrator internals never need to know which tier is active.
type CompletionDetector interface {
	// Wait blocks until task's current turn is judged complete, or ctx
	// is done, whichever comes first. If the pane's process exits first
	// it returns a *ProcessExitedError (except for a TaskKindCommand
	// task, whose exit is its completion).
	Wait(ctx context.Context, task *registry.Task) error
}

// ExecutorFactory constructs the TargetExecutor for a target. Abstracted
// out (rather than calling targets.NewExecutor directly) so tests can
// inject a fake in-memory executor.
type ExecutorFactory func(*registry.Target) (targets.TargetExecutor, error)

// Orchestrator manages task lifecycle against a registry.Store, a
// TargetExecutor (via ExecutorFactory), and a CompletionDetector.
type Orchestrator struct {
	store       registry.Store
	newExecutor ExecutorFactory
	detector    CompletionDetector
	metrics     *metrics.Metrics
	logger      *slog.Logger
	// now is the clock holds are stamped by: time.Now, or a test's.
	now func() time.Time
	// holds serializes the changes to each task's holds (LOOM-265).
	holds holdLocks
	// launches counts, per workspace, the LaunchWithID calls under way
	// (LOOM-318). An archive or a sweep's idle checks it inside its
	// workspace transaction and refuses while one runs; a launch registers
	// before it checks the workspace isn't archived, so the two can't both
	// go ahead.
	launches launchCounter
	// turns are the waits on running turns, which a takeover ends
	// (LOOM-266).
	turns turnWaits
}

// Option configures an Orchestrator constructed via New.
type Option func(*Orchestrator)

// WithMetrics sets the Prometheus metrics bundle the orchestrator should
// record into (LOOM-103). A nil value is accepted and ignored.
func WithMetrics(m *metrics.Metrics) Option {
	return func(o *Orchestrator) { o.metrics = m }
}

// WithLogger sets where the orchestrator logs (LOOM-262: a status write
// that lost its compare-and-set). Default slog.Default(); nil is ignored.
func WithLogger(l *slog.Logger) Option {
	return func(o *Orchestrator) {
		if l != nil {
			o.logger = l
		}
	}
}

// WithClock overrides the clock holds are acquired, renewed and ended by
// (time.Now), so a test decides when a lease runs out. nil is ignored.
func WithClock(now func() time.Time) Option {
	return func(o *Orchestrator) {
		if now != nil {
			o.now = now
		}
	}
}

// New constructs an Orchestrator.
func New(store registry.Store, newExecutor ExecutorFactory, detector CompletionDetector, opts ...Option) *Orchestrator {
	o := &Orchestrator{store: store, newExecutor: newExecutor, detector: detector, logger: slog.Default(), now: time.Now}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// recordTaskTransition records a task status change in metrics. from may
// be empty for newly created tasks.
func (o *Orchestrator) recordTaskTransition(from, to string, kind registry.TaskKind) {
	if o.metrics == nil {
		return
	}
	o.metrics.RecordTaskTransition(from, to, string(kind))
}

// launchCounter counts the launches under way per workspace id.
type launchCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *launchCounter) begin(workspaceID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[workspaceID]++
}

func (c *launchCounter) end(workspaceID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n[workspaceID]--; c.n[workspaceID] <= 0 {
		delete(c.n, workspaceID)
	}
}

func (c *launchCounter) running(workspaceID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[workspaceID] > 0
}
