package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/Loomux/server/internal/metrics"
	"github.com/Loomux/server/registry"
)

// Reaper periodically calls Orchestrator.Reap on tasks that have gone
// idle past a configured threshold (design spec's continuation model,
// LOOM-13/16): a task left open for a follow-up (RelayResult.Done ==
// false, per router) shouldn't hold its tmux session — and whatever
// credential material is only live in that process's environment — open
// forever if no follow-up ever comes.
//
// "Idle" is measured from registry.Task.UpdatedAt, not from any
// conversation-level "last human message" concept — UpdatedAt only
// advances when the orchestrator itself changes the task's state
// (SendMessage, a completion signal via WaitForCompletion, Takeover,
// Release), which is exactly "last agent activity" (a completion signal
// firing is literally the agent's last tool call/output going idle).
//
// HumanTakeover tasks are deliberately excluded from every sweep: once a
// human takes over, further interaction happens by attaching directly to
// the pane (send-keys typed by hand), which never goes through the
// orchestrator and so never advances UpdatedAt — treating a stale
// UpdatedAt as "idle" during an active takeover would risk killing a
// session a human is using right now. There's no reliable activity
// signal for a takeover session available here to reap it safely by.
//
// Running tasks are excluded too, and for a similarly important reason
// (caught by a real end-to-end test, not by inspection): Running means a
// turn is actively in flight — SendMessage was just called and Router is
// blocked in WaitForCompletion, possibly for a long time on a legitimately
// long-running turn. UpdatedAt only advances again once that turn's
// completion signal fires, so a Running task's UpdatedAt ages exactly
// like a genuinely-idle one even though nothing is idle at all. Only
// AwaitingInput — set precisely when a turn concludes and Router leaves
// it open for a follow-up that hasn't arrived yet — is a state where
// "idle since UpdatedAt" actually means "idle."
//
// Two things keep a session open however long it waits (LOOM-227): a
// threshold of zero, which turns idle reaping off altogether, and a
// target whose policy says KeepIdleSessions, such as the one a hub's own
// conversation runs on: its session waits days for the next message,
// and reaping it would lose its context. A target that can't be read is
// treated the same way for that sweep: not knowing isn't a reason to
// close a session.
//
// The sweep also resolves workspaces stuck provisioning (LOOM-60): the
// router bounds its own provisioning and fails the workspace when that
// bound passes, but only while the process that started it is alive. A
// row still provisioning well past that bound — left by a restart
// mid-provisioning, or written before provisioning was bounded — has no
// provisioner left to finish or fail it, so it is marked failed with a
// reason (the row is kept for inspection, like any failed workspace).
//
// And it settles workspaces left active with nothing running (LOOM-318):
// a launch makes a workspace active and a task's end makes it idle, but
// a session that ends otherwise — reaped here, killed, its target's tmux
// server gone or the target rebooted — leaves it active. Each sweep sets
// such a workspace idle once none of its open tasks' sessions runs.
type Reaper struct {
	orch      *Orchestrator
	threshold time.Duration
	logf      func(format string, args ...any)
	now       func() time.Time
	metrics   *metrics.Metrics
	// staleProvisioningAfter is how long a workspace may stay
	// provisioning once its recipe started before the sweep fails it;
	// zero disables that check. stalePreparingAfter is how long it may
	// stay provisioning before its recipe starts, from its creation;
	// zero applies staleProvisioningAfter there too (LOOM-242).
	staleProvisioningAfter time.Duration
	stalePreparingAfter    time.Duration
	// turnRetention is how long task turns are kept; zero keeps them.
	turnRetention time.Duration
	// eventRetention is how long dispatch events are kept; zero keeps
	// them.
	eventRetention time.Duration
}

// ReaperOption configures a Reaper constructed via NewReaper.
type ReaperOption func(*Reaper)

// WithReaperLogger overrides where Reap events are logged. Default:
// log.Printf — this repo has no logging convention of its own yet (same
// gap noted in api's login-throttle work, LOOM-15).
func WithReaperLogger(logf func(format string, args ...any)) ReaperOption {
	return func(r *Reaper) { r.logf = logf }
}

// WithReaperClock overrides the time a sweep judges ages against
// (time.Now): a test then decides exactly what is stale, however slowly
// it runs.
func WithReaperClock(now func() time.Time) ReaperOption {
	return func(r *Reaper) { r.now = now }
}

// WithMetrics sets the Prometheus metrics bundle the reaper should record
// into (LOOM-103). A nil value is accepted and ignored.
func WithReaperMetrics(m *metrics.Metrics) ReaperOption {
	return func(r *Reaper) { r.metrics = m }
}

// WithStaleProvisioningAfter makes each sweep fail workspaces still
// provisioning longer than d after their recipe started (LOOM-60,
// LOOM-242; before it starts, see WithStalePreparingAfter). d must
// exceed the router's own provisioning bound, so a live provisioning is
// never touched. Zero (the default) disables the check.
func WithStaleProvisioningAfter(d time.Duration) ReaperOption {
	return func(r *Reaper) { r.staleProvisioningAfter = d }
}

// WithStalePreparingAfter sets how long a workspace may stay
// provisioning before its recipe starts, counted from its creation
// (LOOM-242): the start-and-check of its target that comes first may
// wait out a machine's image pull, far longer than the recipe's own
// bound. Like staleProvisioningAfter it must exceed what the router
// itself allows that stage. Zero (the default) applies
// staleProvisioningAfter from the creation, as before.
func WithStalePreparingAfter(d time.Duration) ReaperOption {
	return func(r *Reaper) { r.stalePreparingAfter = d }
}

// WithTurnRetention makes each sweep delete task turns (LOOM-91's
// per-turn transcript) recorded more than d ago (LOOM-122). Zero (the
// default) keeps them.
func WithTurnRetention(d time.Duration) ReaperOption {
	return func(r *Reaper) { r.turnRetention = d }
}

// WithEventRetention makes each sweep delete dispatch events (LOOM-110's
// audit trail) recorded more than d ago, and waits on the user (LOOM-322)
// that ended more than d ago. Zero (the default) keeps them.
func WithEventRetention(d time.Duration) ReaperOption {
	return func(r *Reaper) { r.eventRetention = d }
}

// NewReaper constructs a Reaper. threshold is how long a reapable task
// can go without a state change before Sweep tears its session down;
// zero (or less) reaps none.
func NewReaper(orch *Orchestrator, threshold time.Duration, opts ...ReaperOption) *Reaper {
	r := &Reaper{orch: orch, threshold: threshold, logf: log.Printf, now: time.Now}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run blocks, calling Sweep every interval until ctx is done. Stuck
// provisioning is checked once immediately as well, so rows a restart
// left behind are resolved at startup rather than an interval later.
func (r *Reaper) Run(ctx context.Context, interval time.Duration) {
	if workspaces, err := r.orch.store.ListWorkspaces(ctx); err == nil {
		r.failStaleProvisioning(ctx, workspaces, r.now().UTC())
	} else {
		r.logf("orchestrator: reaper: startup: list workspaces: %v", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.Sweep(ctx)
		}
	}
}

// Sweep runs one pass immediately, across every workspace: every
// reapable task idle past threshold gets torn down via Orchestrator.Reap,
// then every active workspace with no session left running is set idle.
// Exported so callers (and tests) can trigger a deterministic pass
// instead of waiting on Run's ticker.
func (r *Reaper) Sweep(ctx context.Context) {
	workspaces, err := r.orch.store.ListWorkspaces(ctx)
	if err != nil {
		r.logf("orchestrator: reaper: sweep: list workspaces: %v", err)
		return
	}

	now := r.now().UTC()
	r.failStaleProvisioning(ctx, workspaces, now)
	if r.turnRetention > 0 {
		if n, err := r.orch.store.DeleteTaskTurnsBefore(ctx, now.Add(-r.turnRetention)); err != nil {
			r.logf("orchestrator: reaper: turn retention: %v", err)
		} else if n > 0 {
			r.logf("orchestrator: reaper: deleted %d task turns older than %s", n, r.turnRetention)
		}
	}
	if r.eventRetention > 0 {
		if n, err := r.orch.store.DeleteDispatchEventsBefore(ctx, now.Add(-r.eventRetention)); err != nil {
			r.logf("orchestrator: reaper: event retention: %v", err)
		} else if n > 0 {
			r.logf("orchestrator: reaper: deleted %d dispatch events older than %s", n, r.eventRetention)
		}
		if n, err := r.orch.store.DeleteWaitsEndedBefore(ctx, now.Add(-r.eventRetention)); err != nil {
			r.logf("orchestrator: reaper: wait retention: %v", err)
		} else if n > 0 {
			r.logf("orchestrator: reaper: deleted %d waits ended more than %s ago", n, r.eventRetention)
		}
	}
	r.reapIdle(ctx, workspaces, now)
	r.reconcileActive(ctx, workspaces)
}

// reapIdle reaps every reapable task of workspaces idle past threshold.
func (r *Reaper) reapIdle(ctx context.Context, workspaces []*registry.Workspace, now time.Time) {
	if r.threshold <= 0 {
		return
	}
	keep := map[string]bool{} // by target id, read once per sweep
	for _, ws := range workspaces {
		kept, seen := keep[ws.TargetID]
		if !seen {
			target, err := r.orch.store.GetTarget(ctx, ws.TargetID)
			if err != nil {
				r.logf("orchestrator: reaper: sweep: get target %s: %v (its sessions are kept this sweep)", ws.TargetID, err)
			}
			kept = err != nil || target.Policy.KeepIdleSessions
			keep[ws.TargetID] = kept
		}
		if kept {
			continue
		}
		tasks, err := r.orch.store.ListTasksByWorkspace(ctx, ws.ID)
		if err != nil {
			r.logf("orchestrator: reaper: sweep: list tasks for workspace %s: %v", ws.ID, err)
			continue
		}
		for _, task := range tasks {
			if !isReapable(task) {
				continue
			}
			idleFor := now.Sub(task.UpdatedAt)
			if idleFor < r.threshold {
				continue
			}
			if err := r.orch.Reap(ctx, task.ID); err != nil {
				r.logf("orchestrator: reaper: reap task %s: %v", task.ID, err)
				continue
			}
			r.logf("orchestrator: reaper: reaped task %s (idle %s)", task.ID, idleFor.Round(time.Second))
			if r.metrics != nil {
				r.metrics.RecordReaperTask()
			}
		}
	}
}

// reconcileActive sets idle every active workspace of workspaces none
// of whose open tasks still has its session (LOOM-318): one reaped in
// this sweep or before, or ended outside Loomux — killed, its tmux
// server gone, its target rebooted. It runs after reapIdle, so a
// workspace whose last session was just reaped is idle at once, and
// whatever the threshold. A target that can't be asked keeps its
// workspaces active and isn't asked again this sweep; its workspaces
// that need no look at it are still settled.
func (r *Reaper) reconcileActive(ctx context.Context, workspaces []*registry.Workspace) {
	unchecked := map[string]bool{} // by target id
	for _, ws := range workspaces {
		if ws.Status != registry.WorkspaceStatusActive {
			continue
		}
		cur, err := r.orch.store.GetWorkspace(ctx, ws.ID) // reapIdle may have taken a while
		if err != nil {
			continue
		}
		// A target found down isn't asked again, but its other workspaces
		// are still settled when they need no look at it (no open task,
		// or only reaped ones).
		idle, err := r.orch.reconcileActiveWorkspace(ctx, cur, !unchecked[ws.TargetID])
		switch {
		case errors.Is(err, errSessionsUnchecked):
			unchecked[ws.TargetID] = true
		case err != nil:
			r.logf("orchestrator: reaper: reconcile workspace %s: %v", ws.ID, err)
		case idle:
			r.logf("orchestrator: reaper: set workspace %s idle: none of its sessions runs any more", ws.ID)
		}
	}
}

// failStaleProvisioning marks failed every workspace in workspaces that
// has been provisioning too long (LOOM-60): staleProvisioningAfter since
// its recipe started, or stalePreparingAfter since its creation while
// the recipe hasn't (LOOM-242). The recipe's start is the workspace's
// LastUsedAt, which Launch stamps when the recipe's session starts: a
// provisioning workspace runs no other task. The status is re-read just
// before the write, so a provisioning that finished since the list was
// taken is left as it ended.
func (r *Reaper) failStaleProvisioning(ctx context.Context, workspaces []*registry.Workspace, now time.Time) {
	if r.staleProvisioningAfter <= 0 {
		return
	}
	for _, ws := range workspaces {
		if ws.Status != registry.WorkspaceStatusProvisioning || !r.provisioningStale(ws, now) {
			continue
		}
		cur, err := r.orch.store.GetWorkspace(ctx, ws.ID)
		if err != nil {
			r.logf("orchestrator: reaper: stale provisioning: get workspace %s: %v", ws.ID, err)
			continue
		}
		if cur.Status != registry.WorkspaceStatusProvisioning {
			continue
		}
		if !r.provisioningStale(cur, now) {
			continue
		}
		since, from := cur.CreatedAt, "the workspace was created, before its recipe started"
		if cur.LastUsedAt != nil {
			since, from = *cur.LastUsedAt, "its recipe started"
		}
		age := now.Sub(since).Round(time.Second)
		reason := fmt.Sprintf("provisioning did not finish: still provisioning %s after %s, "+
			"with nothing left running it (Loomux restarted mid-provisioning, or the row predates bounded provisioning)", age, from)
		// On the row as it is now, in one transaction (LOOM-318): a
		// provisioning that finished, or a status set, since the read stands.
		err = r.orch.store.UpdateWorkspaceIf(ctx, ws.ID, func(c *registry.Workspace) error {
			if c.Status != registry.WorkspaceStatusProvisioning || !sameTime(c.LastUsedAt, cur.LastUsedAt) {
				return errNoChange
			}
			c.Status = registry.WorkspaceStatusFailed
			c.StatusReason = reason
			return nil
		})
		if errors.Is(err, errNoChange) {
			continue
		}
		if err != nil {
			r.logf("orchestrator: reaper: stale provisioning: mark workspace %s failed: %v", ws.ID, err)
			continue
		}
		r.logf("orchestrator: reaper: marked workspace %s failed (provisioning for %s)", ws.ID, age)
	}
}

// provisioningStale is whether ws has been provisioning past its limit
// (see failStaleProvisioning).
func (r *Reaper) provisioningStale(ws *registry.Workspace, now time.Time) bool {
	if ws.LastUsedAt != nil {
		return now.Sub(*ws.LastUsedAt) >= r.staleProvisioningAfter
	}
	limit := r.stalePreparingAfter
	if limit <= 0 {
		limit = r.staleProvisioningAfter
	}
	return now.Sub(ws.CreatedAt) >= limit
}

// isReapable reports whether t is a candidate for idle-reaping at all —
// AwaitingInput only, and not reaped already: a reaped task keeps its
// status and its updated_at (LOOM-322), so it would be idle at every
// sweep. See the Reaper doc comment for why Running and HumanTakeover are
// excluded; Completed/Failed are already terminal, no live session to
// speak of.
func isReapable(t *registry.Task) bool {
	return t.Status == registry.TaskStatusAwaitingInput && t.ReapedAt == nil
}
