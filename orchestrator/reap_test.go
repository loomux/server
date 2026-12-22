package orchestrator_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
)

func TestReap_KillsSessionAndSetsReapedAt(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()

	task, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if err := o.Reap(ctx, task.ID); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	stored, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	// Status is deliberately unchanged — a reaped task is still logically
	// open; only its session is gone.
	if stored.Status != registry.TaskStatusRunning {
		t.Fatalf("Status = %q, want unchanged %q", stored.Status, registry.TaskStatusRunning)
	}
	if stored.ReapedAt == nil {
		t.Fatal("ReapedAt is nil, want set")
	}

	exists, err := exec.HasSession(ctx, task.TmuxSession)
	if err != nil {
		t.Fatalf("HasSession: %v", err)
	}
	if exists {
		t.Fatal("session still exists after Reap, want torn down")
	}

	updatedWS, err := store.GetWorkspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if updatedWS.Status != registry.WorkspaceStatusActive {
		t.Fatalf("workspace Status = %q, want unchanged %q (reaping only tears down the session, nothing else structural)", updatedWS.Status, registry.WorkspaceStatusActive)
	}
}

func TestReap_AlreadyGoneSession_IsIdempotent(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()

	task, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	// Simulate the session having already vanished some other way (crash,
	// manual kill) before the reaper got to it.
	if err := exec.KillSession(ctx, task.TmuxSession); err != nil {
		t.Fatalf("KillSession (setup): %v", err)
	}

	if err := o.Reap(ctx, task.ID); err != nil {
		t.Fatalf("Reap on an already-gone session: %v, want no error", err)
	}

	stored, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if stored.ReapedAt == nil {
		t.Fatal("ReapedAt is nil, want set even though the session was already gone")
	}
}

func TestReap_UnknownTask_ReturnsNotFound(t *testing.T) {
	_, _, _, _, o := setup(t)
	err := o.Reap(context.Background(), "does-not-exist")
	if !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("Reap on unknown task: err = %v, want ErrNotFound", err)
	}
}

// TestReaper_Sweep_ReapsOnlyIdleNonTerminalTasks covers the sweep's
// filtering: only an AwaitingInput task idle past threshold gets reaped —
// a task within threshold, a terminal (Completed) task, a HumanTakeover
// task, and a Running task (however old, mid-turn is not idle) all do
// not — real time passage (small threshold + sleep), not backdated
// timestamps, matching this repo's existing fast-test conventions (e.g.
// router's shortIdleAgentTypes).
func TestReaper_Sweep_ReapsOnlyIdleNonTerminalTasks(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()

	idleAwaiting, err := o.Launch(ctx, ws.ID, "conv-idle", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch (idleAwaiting): %v", err)
	}
	idleAwaiting.Status = registry.TaskStatusAwaitingInput
	if err := store.UpdateTask(ctx, idleAwaiting); err != nil {
		t.Fatalf("UpdateTask (idleAwaiting): %v", err)
	}

	idleTakeover, err := o.Launch(ctx, ws.ID, "conv-takeover", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch (idleTakeover): %v", err)
	}
	takeOver(t, o, idleTakeover.ID)

	idleCompleted, err := o.Launch(ctx, ws.ID, "conv-completed", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch (idleCompleted): %v", err)
	}
	if err := o.Complete(ctx, idleCompleted.ID, registry.TaskStatusRunning, "done"); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// Left Running (never sent a message, never completed) and allowed to
	// age past threshold just like the three above — this is the case a
	// real end-to-end test caught: a Running task means a turn is
	// actively in flight, however long it takes, not "idle waiting for a
	// follow-up." Must never be reaped regardless of how old UpdatedAt
	// gets.
	longRunning, err := o.Launch(ctx, ws.ID, "conv-long-running", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch (longRunning): %v", err)
	}

	threshold := 50 * time.Millisecond
	time.Sleep(threshold + 30*time.Millisecond) // let the four above go idle past threshold

	// Launched right before sweeping — well within threshold, must not
	// be reaped.
	freshRunning, err := o.Launch(ctx, ws.ID, "conv-fresh", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch (freshRunning): %v", err)
	}

	reaper := orchestrator.NewReaper(o, threshold, orchestrator.WithReaperLogger(func(string, ...any) {}))
	reaper.Sweep(ctx)

	assertReaped := func(id string, want bool) {
		t.Helper()
		got, err := store.GetTask(ctx, id)
		if err != nil {
			t.Fatalf("GetTask(%s): %v", id, err)
		}
		if (got.ReapedAt != nil) != want {
			t.Fatalf("task %s ReapedAt = %v, want set=%v", id, got.ReapedAt, want)
		}
	}
	assertReaped(idleAwaiting.ID, true)
	assertReaped(freshRunning.ID, false)
	assertReaped(idleTakeover.ID, false)  // human-takeover is deliberately excluded — see Reaper doc comment
	assertReaped(idleCompleted.ID, false) // terminal, nothing to reap
	assertReaped(longRunning.ID, false)   // Running: a turn is in flight, not idle — see Reaper doc comment

	exists, err := exec.HasSession(ctx, idleAwaiting.TmuxSession)
	if err != nil {
		t.Fatalf("HasSession: %v", err)
	}
	if exists {
		t.Fatal("idleAwaiting session still exists after sweep, want torn down")
	}
}

// TestReaper_Run_SweepsOnTickerUntilCancelled proves the ticker-driven
// loop itself works end-to-end (not just Sweep called directly).
func TestReaper_Run_SweepsOnTickerUntilCancelled(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()

	task, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	task.Status = registry.TaskStatusAwaitingInput
	if err := store.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	time.Sleep(20 * time.Millisecond) // clear the tiny threshold below

	reaper := orchestrator.NewReaper(o, 10*time.Millisecond, orchestrator.WithReaperLogger(func(string, ...any) {}))
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reaper.Run(runCtx, 10*time.Millisecond)
	}()

	deadline := time.After(2 * time.Second)
	for {
		exists, err := exec.HasSession(ctx, task.TmuxSession)
		if err != nil {
			t.Fatalf("HasSession: %v", err)
		}
		if !exists {
			break
		}
		select {
		case <-deadline:
			t.Fatal("Run never reaped the idle task within the deadline")
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after ctx was cancelled")
	}
}

// newProvisioningWorkspace stores a workspace left in provisioning, as a
// restart mid-provisioning (or pre-LOOM-90 code) would leave it (LOOM-60).
func newProvisioningWorkspace(t *testing.T, store registry.Store, targetID, name string) *registry.Workspace {
	t.Helper()
	ws := &registry.Workspace{
		ID:        "ws-" + name,
		Name:      name,
		TargetID:  targetID,
		Status:    registry.WorkspaceStatusProvisioning,
		IsDynamic: true,
	}
	if err := store.CreateWorkspace(context.Background(), ws); err != nil {
		t.Fatalf("CreateWorkspace(%s): %v", name, err)
	}
	return ws
}

// TestReaper_Sweep_FailsStaleProvisioningWorkspaces (LOOM-60): a
// workspace still provisioning past the provisioning bound has no live
// provisioner — the router fails its own provisioning at that bound — so
// the sweep marks it failed with a reason the API shows, keeping the row.
// One still within the bound, or in any other status, is left alone.
func TestReaper_Sweep_FailsStaleProvisioningWorkspaces(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()

	// Ages are judged against an injected clock, set between the two
	// rows' ages: the result can't depend on how fast the test runs.
	staleAfter := time.Hour
	stale := newProvisioningWorkspace(t, store, ws.TargetID, "stale")
	time.Sleep(10 * time.Millisecond)
	fresh := newProvisioningWorkspace(t, store, ws.TargetID, "fresh")
	gap := fresh.CreatedAt.Sub(stale.CreatedAt)
	if gap <= 0 {
		t.Fatalf("fresh (%v) isn't newer than stale (%v)", fresh.CreatedAt, stale.CreatedAt)
	}
	now := stale.CreatedAt.Add(staleAfter + gap/2)

	reaper := orchestrator.NewReaper(o, time.Hour,
		orchestrator.WithReaperLogger(func(string, ...any) {}),
		orchestrator.WithStaleProvisioningAfter(staleAfter),
		orchestrator.WithReaperClock(func() time.Time { return now }))
	reaper.Sweep(ctx)

	got, err := store.GetWorkspace(ctx, stale.ID)
	if err != nil {
		t.Fatalf("GetWorkspace(stale): %v", err)
	}
	if got.Status != registry.WorkspaceStatusFailed {
		t.Fatalf("stale workspace Status = %q, want %q", got.Status, registry.WorkspaceStatusFailed)
	}
	if !strings.Contains(got.StatusReason, "provisioning did not finish") {
		t.Fatalf("stale workspace StatusReason = %q, want it to say provisioning did not finish", got.StatusReason)
	}

	for _, id := range []string{fresh.ID, ws.ID} {
		before, err := store.GetWorkspace(ctx, id)
		if err != nil {
			t.Fatalf("GetWorkspace(%s): %v", id, err)
		}
		if before.Status == registry.WorkspaceStatusFailed {
			t.Fatalf("workspace %s Status = failed, want it left alone", id)
		}
	}
}

// LOOM-242: a provisioning's age counts from its recipe's start
// (LastUsedAt, which Launch stamps when the recipe's session starts),
// not the row's creation: the start-and-check before it may wait out a
// machine's image pull. Before the recipe starts, the longer preparing
// limit applies, from the row's creation.
func TestReaper_Sweep_StaleProvisioningCountsFromTheRecipe(t *testing.T) {
	const recipeLimit, preparingLimit = time.Hour, 3 * time.Hour
	type tc struct {
		name           string
		recipeStarted  time.Duration // after the row's creation; 0: not yet
		now            time.Duration // after the row's creation
		wantFailed     bool
		wantReasonPart string
	}
	for _, c := range []tc{
		{name: "preparing, past the recipe's limit", now: 2 * time.Hour},
		{name: "preparing, past its own limit", now: 4 * time.Hour, wantFailed: true, wantReasonPart: "before its recipe started"},
		{name: "recipe started recently", recipeStarted: 3*time.Hour + 30*time.Minute, now: 4 * time.Hour},
		{name: "recipe started long ago", recipeStarted: time.Hour, now: 2*time.Hour + 30*time.Minute, wantFailed: true, wantReasonPart: "after its recipe started"},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, ws, _, _, o := setup(t)
			ctx := context.Background()
			p := newProvisioningWorkspace(t, store, ws.TargetID, "p")
			if c.recipeStarted > 0 {
				at := p.CreatedAt.Add(c.recipeStarted)
				p.LastUsedAt = &at
				if err := store.UpdateWorkspace(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			now := p.CreatedAt.Add(c.now)
			orchestrator.NewReaper(o, time.Hour,
				orchestrator.WithReaperLogger(func(string, ...any) {}),
				orchestrator.WithStaleProvisioningAfter(recipeLimit),
				orchestrator.WithStalePreparingAfter(preparingLimit),
				orchestrator.WithReaperClock(func() time.Time { return now })).Sweep(ctx)
			got, err := store.GetWorkspace(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			if failed := got.Status == registry.WorkspaceStatusFailed; failed != c.wantFailed {
				t.Fatalf("status %s (%s), want failed %v", got.Status, got.StatusReason, c.wantFailed)
			}
			if c.wantFailed && !strings.Contains(got.StatusReason, c.wantReasonPart) {
				t.Errorf("reason %q, want it to say %q", got.StatusReason, c.wantReasonPart)
			}
		})
	}
}

// TestReaper_Run_FailsStaleProvisioningAtStart (LOOM-60): rows a restart
// left provisioning are resolved as soon as the reaper starts, not an
// interval later (the default interval is an hour).
func TestReaper_Run_FailsStaleProvisioningAtStart(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()

	stale := newProvisioningWorkspace(t, store, ws.TargetID, "stale")
	time.Sleep(20 * time.Millisecond)

	reaper := orchestrator.NewReaper(o, time.Hour,
		orchestrator.WithReaperLogger(func(string, ...any) {}),
		orchestrator.WithStaleProvisioningAfter(10*time.Millisecond))
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		reaper.Run(runCtx, time.Hour)
	}()
	defer func() { cancel(); <-done }()

	deadline := time.After(2 * time.Second)
	for {
		got, err := store.GetWorkspace(ctx, stale.ID)
		if err != nil {
			t.Fatalf("GetWorkspace: %v", err)
		}
		if got.Status == registry.WorkspaceStatusFailed {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("stale workspace still %q after Run started, want failed without waiting an interval", got.Status)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// LOOM-120: a task failed while Reap is tearing its session down (the
// router's stale-session fallback, say) stays failed — Reap records only
// ReapedAt, never the row it read before the kill.
func TestReap_ConcurrentFailIsNotReverted(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	task, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	exec.onKill = func() {
		if err := o.Fail(ctx, task.ID, registry.TaskStatusRunning, registry.TaskFailure{Class: registry.ErrorClassSessionLost, Reason: "session no longer exists"}); err != nil {
			t.Errorf("Fail: %v", err)
		}
	}
	if err := o.Reap(ctx, task.ID); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	stored, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if stored.Status != registry.TaskStatusFailed || stored.ErrorClass != registry.ErrorClassSessionLost {
		t.Errorf("task after a concurrent Fail = %s/%s, want failed/session_lost kept", stored.Status, stored.ErrorClass)
	}
	if stored.ReapedAt == nil {
		t.Error("ReapedAt not set")
	}
}

// LOOM-122: with a turn retention set, each sweep deletes turns recorded
// before it; without one, turns are kept.
func TestReaper_TurnRetention(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task, err := o.Launch(ctx, ws.ID, "c", registry.TaskKindShell, "", "ls")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := store.CreateTaskTurn(ctx, &registry.TaskTurn{ID: "turn-1", TaskID: task.ID}); err != nil {
		t.Fatalf("CreateTaskTurn: %v", err)
	}

	orchestrator.NewReaper(o, time.Hour).Sweep(ctx)
	if turns, _ := store.ListTaskTurns(ctx, task.ID); len(turns) != 1 {
		t.Fatalf("turns after a sweep without retention = %d, want 1", len(turns))
	}
	orchestrator.NewReaper(o, time.Hour, orchestrator.WithTurnRetention(time.Hour)).Sweep(ctx)
	if turns, _ := store.ListTaskTurns(ctx, task.ID); len(turns) != 1 {
		t.Fatalf("a fresh turn was deleted by a 1h retention")
	}
	orchestrator.NewReaper(o, time.Hour, orchestrator.WithTurnRetention(time.Nanosecond)).Sweep(ctx)
	if turns, _ := store.ListTaskTurns(ctx, task.ID); len(turns) != 0 {
		t.Fatalf("turns past retention = %d, want 0", len(turns))
	}
}

// LOOM-110: with an event retention set, each sweep deletes dispatch
// events recorded before it; without one, they are kept.
func TestReaper_EventRetention(t *testing.T) {
	store, _, _, _, o := setup(t)
	ctx := context.Background()
	if err := store.CreateDispatchEvent(ctx, &registry.DispatchEvent{ID: "e1", ConversationID: "c", Kind: registry.EventDecision}); err != nil {
		t.Fatalf("CreateDispatchEvent: %v", err)
	}
	count := func() int {
		events, _ := store.ListDispatchEventsByConversation(ctx, "c")
		return len(events)
	}

	orchestrator.NewReaper(o, time.Hour).Sweep(ctx)
	if n := count(); n != 1 {
		t.Fatalf("events after a sweep without retention = %d, want 1", n)
	}
	orchestrator.NewReaper(o, time.Hour, orchestrator.WithEventRetention(time.Hour)).Sweep(ctx)
	if n := count(); n != 1 {
		t.Fatalf("a fresh event was deleted by a 1h retention")
	}
	orchestrator.NewReaper(o, time.Hour, orchestrator.WithEventRetention(time.Nanosecond)).Sweep(ctx)
	if n := count(); n != 0 {
		t.Fatalf("events past retention = %d, want 0", n)
	}
}

// LOOM-322: the record of waits on the user is kept as long as the events.
func TestReaper_EventRetentionCoversWaits(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task := awaitingTask(t, store, o, ws, "conv-1")
	if err := o.Complete(ctx, task.ID, registry.TaskStatusAwaitingInput, ""); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	count := func() int {
		waits, _, err := store.ListWaits(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return len(waits)
	}
	for _, tc := range []struct {
		opts []orchestrator.ReaperOption
		want int
	}{
		{nil, 1},
		{[]orchestrator.ReaperOption{orchestrator.WithEventRetention(time.Hour)}, 1},
		{[]orchestrator.ReaperOption{orchestrator.WithEventRetention(time.Nanosecond)}, 0},
	} {
		orchestrator.NewReaper(o, time.Hour, tc.opts...).Sweep(ctx)
		if n := count(); n != tc.want {
			t.Errorf("waits after a sweep with %d options = %d, want %d", len(tc.opts), n, tc.want)
		}
	}
}

// LOOM-322: a reaped task keeps its updated_at, the time it has waited
// since, and isn't reaped again at each later sweep for being idle.
func TestReaper_ReapsOnceAndKeepsWaitingSince(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task := awaitingTask(t, store, o, ws, "conv-1")
	before, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	reaped := 0
	reaper := orchestrator.NewReaper(o, 24*time.Hour,
		orchestrator.WithReaperLogger(func(format string, _ ...any) {
			if strings.Contains(format, "reaped task") {
				reaped++
			}
		}),
		orchestrator.WithReaperClock(func() time.Time { return time.Now().Add(48 * time.Hour) }))
	reaper.Sweep(ctx)
	first := reapedAt(t, store, task.ID)
	reaper.Sweep(ctx)
	if again := reapedAt(t, store, task.ID); reaped != 1 || first == nil || !again.Equal(*first) {
		t.Errorf("reaped %d times, at %v then %v; want once", reaped, first, again)
	}
	after, err := store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at moved from %v to %v when reaped", before.UpdatedAt, after.UpdatedAt)
	}
}

// awaitingTask launches a task in ws and leaves it waiting for a
// follow-up, the one state the reaper closes.
func awaitingTask(t *testing.T, store registry.Store, o *orchestrator.Orchestrator, ws *registry.Workspace, conv string) *registry.Task {
	t.Helper()
	ctx := context.Background()
	task, err := o.Launch(ctx, ws.ID, conv, registry.TaskKindAgent, "claude-code", "claude")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	task.Status = registry.TaskStatusAwaitingInput
	if err := store.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	return task
}

func reapedAt(t *testing.T, store registry.Store, id string) *time.Time {
	t.Helper()
	got, err := store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", id, err)
	}
	return got.ReapedAt
}

// TestReaper_KeepIdleSessionsTarget (LOOM-227): a target whose policy
// keeps idle sessions (a hub's) has none reaped however long they wait;
// another target's are reaped as before, and clearing the policy makes
// the kept one reapable again.
func TestReaper_KeepIdleSessionsTarget(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	hub := &registry.Target{ID: "hub-target", Name: "cc", Kind: registry.TargetKindLocal, Policy: registry.TargetPolicy{KeepIdleSessions: true}}
	if err := store.CreateTarget(ctx, hub); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}
	hubWS := &registry.Workspace{ID: "hub-ws", Name: "orchestrator", Path: "/data/work/orchestrator", TargetID: hub.ID, Status: registry.WorkspaceStatusIdle}
	if err := store.CreateWorkspace(ctx, hubWS); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	hubTask := awaitingTask(t, store, o, hubWS, "conv-hub")
	other := awaitingTask(t, store, o, ws, "conv-other")

	later := time.Now().Add(30 * 24 * time.Hour)
	reaper := orchestrator.NewReaper(o, 24*time.Hour, orchestrator.WithReaperLogger(func(string, ...any) {}),
		orchestrator.WithReaperClock(func() time.Time { return later }))
	reaper.Sweep(ctx)
	if reapedAt(t, store, hubTask.ID) != nil {
		t.Error("the hub's session was reaped though its target keeps idle sessions")
	}
	if live, _ := exec.HasSession(ctx, hubTask.TmuxSession); !live {
		t.Error("the hub's tmux session is gone")
	}
	if reapedAt(t, store, other.ID) == nil {
		t.Error("another target's idle session wasn't reaped")
	}

	hub.Policy.KeepIdleSessions = false
	if err := store.UpdateTarget(ctx, hub); err != nil {
		t.Fatalf("UpdateTarget: %v", err)
	}
	reaper.Sweep(ctx)
	if reapedAt(t, store, hubTask.ID) == nil {
		t.Error("with the policy cleared, the idle session wasn't reaped")
	}
}

// TestReaper_ZeroThresholdReapsNothing (LOOM-227): threshold zero turns
// idle reaping off; the sweep's other work (retention) still runs.
func TestReaper_ZeroThresholdReapsNothing(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task := awaitingTask(t, store, o, ws, "conv-1")
	if err := store.CreateDispatchEvent(ctx, &registry.DispatchEvent{ID: "e1", ConversationID: "c", Kind: registry.EventDecision}); err != nil {
		t.Fatalf("CreateDispatchEvent: %v", err)
	}
	later := time.Now().Add(365 * 24 * time.Hour)
	orchestrator.NewReaper(o, 0, orchestrator.WithReaperLogger(func(string, ...any) {}),
		orchestrator.WithReaperClock(func() time.Time { return later }),
		orchestrator.WithEventRetention(time.Hour)).Sweep(ctx)
	if reapedAt(t, store, task.ID) != nil {
		t.Error("a zero threshold reaped an idle session")
	}
	if events, _ := store.ListDispatchEventsByConversation(ctx, "c"); len(events) != 0 {
		t.Errorf("event retention didn't run with idle reaping off: %d left", len(events))
	}
}

// targetErrStore fails every GetTarget.
type targetErrStore struct{ registry.Store }

func (targetErrStore) GetTarget(context.Context, string) (*registry.Target, error) {
	return nil, errors.New("database is locked")
}

// TestReaper_UnreadableTargetKeepsSessions: a sweep that can't read a
// workspace's target can't tell whether it keeps idle sessions, so it
// closes none of that workspace's.
func TestReaper_UnreadableTargetKeepsSessions(t *testing.T) {
	store, ws, exec, detector, _ := setup(t)
	ctx := context.Background()
	o := orchestrator.New(store, exec.factory(), detector)
	task := awaitingTask(t, store, o, ws, "conv-1")
	var logged []string
	later := time.Now().Add(30 * 24 * time.Hour)
	orchestrator.NewReaper(orchestrator.New(targetErrStore{store}, exec.factory(), detector), time.Hour,
		orchestrator.WithReaperLogger(func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }),
		orchestrator.WithReaperClock(func() time.Time { return later })).Sweep(ctx)
	if reapedAt(t, store, task.ID) != nil {
		t.Error("a session was reaped though its target couldn't be read")
	}
	if len(logged) == 0 || !strings.Contains(strings.Join(logged, "\n"), "kept this sweep") {
		t.Errorf("logged = %q, want the unreadable target noted", logged)
	}
}
