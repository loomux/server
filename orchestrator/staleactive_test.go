package orchestrator_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/internal/tmuxtest"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/orchestrator/detectortest"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets/executortest"
)

// LOOM-318: a workspace is made active by a launch and idle by a task's
// end, so a session that ends any other way — reaped, killed, its
// target's tmux server gone — left it active for good, and archiving it
// answered 409 "the workspace is active" with nothing running.

func workspaceStatus(t *testing.T, store registry.Store, id string) registry.WorkspaceStatus {
	t.Helper()
	ws, err := store.GetWorkspace(context.Background(), id)
	if err != nil {
		t.Fatalf("GetWorkspace(%s): %v", id, err)
	}
	return ws.Status
}

func taskStatus(t *testing.T, store registry.Store, id string) registry.TaskStatus {
	t.Helper()
	task, err := store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("GetTask(%s): %v", id, err)
	}
	return task.Status
}

// conflictReason is err's *registry.ConflictError reason, failing the
// test when err is none.
func conflictReason(t *testing.T, err error) string {
	t.Helper()
	var conflict *registry.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want a *registry.ConflictError", err)
	}
	return conflict.Reason
}

// siblingWorkspace is a second idle workspace on ws's target.
func siblingWorkspace(t *testing.T, store registry.Store, ws *registry.Workspace) *registry.Workspace {
	t.Helper()
	sib := &registry.Workspace{ID: uuid.NewString(), Name: "sibling-" + t.Name(), Path: "/fixture/sibling",
		TargetID: ws.TargetID, Status: registry.WorkspaceStatusIdle}
	if err := store.CreateWorkspace(context.Background(), sib); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	return sib
}

// realTmuxWorkspace is a workspace on a local target driven through a
// real tmux server of the test's own, and that server's socket.
func realTmuxWorkspace(t *testing.T) (registry.Store, *registry.Workspace, *orchestrator.Orchestrator, string) {
	t.Helper()
	store := newTestStore(t)
	ctx := context.Background()
	target := &registry.Target{ID: uuid.NewString(), Name: "real-" + t.Name(), Kind: registry.TargetKindLocal}
	if err := store.CreateTarget(ctx, target); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}
	ws := &registry.Workspace{ID: uuid.NewString(), Name: "real-ws-" + t.Name(), Path: t.TempDir(),
		TargetID: target.ID, Status: registry.WorkspaceStatusIdle}
	if err := store.CreateWorkspace(ctx, ws); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	socket := tmuxtest.Socket(t)
	return store, ws, orchestrator.New(store, executortest.NewExecutor(socket), detectortest.NewManualDetector()), socket
}

// leftOpen launches a shell task in ws on real tmux and leaves it
// waiting for a follow-up, as a turn the router didn't close does.
func leftOpen(t *testing.T, store registry.Store, o *orchestrator.Orchestrator, ws *registry.Workspace) *registry.Task {
	t.Helper()
	ctx := context.Background()
	task, err := o.Launch(ctx, ws.ID, "conv-"+t.Name(), registry.TaskKindShell, "", "")
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	task.Status = registry.TaskStatusAwaitingInput
	if err := store.UpdateTask(ctx, task); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	return task
}

// The signal itself, on real tmux: while the session runs, archive is
// refused; once the target's tmux server is gone, it archives.
func TestArchiveWorkspace_TmuxServerGone_RealTmux(t *testing.T) {
	store, ws, o, socket := realTmuxWorkspace(t)
	ctx := context.Background()
	task := leftOpen(t, store, o, ws)

	if reason := conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID)); !strings.Contains(reason, task.ID) {
		t.Fatalf("archive with the session running: reason %q, want it to name task %s", reason, task.ID)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Fatalf("after the refused archive: status %q, want active", got)
	}

	tmuxtest.Kill(socket)
	if err := o.ArchiveWorkspace(ctx, ws.ID); err != nil {
		t.Fatalf("archive once the tmux server is gone: %v", err)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusArchived {
		t.Fatalf("after archive: status %q, want archived", got)
	}
	if got := taskStatus(t, store, task.ID); got != registry.TaskStatusAwaitingInput {
		t.Fatalf("task status %q after archive, want it left awaiting-input", got)
	}
}

// The periodic path, on real tmux: the reaper's sweep keeps a workspace
// with a running session active, and sets it idle once the target's
// tmux server is gone — with idle reaping off, too.
func TestReaper_Sweep_TmuxServerGone_RealTmux(t *testing.T) {
	store, ws, o, socket := realTmuxWorkspace(t)
	ctx := context.Background()
	leftOpen(t, store, o, ws)
	reaper := orchestrator.NewReaper(o, 0, orchestrator.WithReaperLogger(func(string, ...any) {}))

	reaper.Sweep(ctx)
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Fatalf("sweep with the session running: status %q, want active", got)
	}
	tmuxtest.Kill(socket)
	reaper.Sweep(ctx)
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusIdle {
		t.Fatalf("sweep once the tmux server is gone: status %q, want idle", got)
	}
}

func TestArchiveWorkspace_LiveSessionStillBlocks(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task := awaitingTask(t, store, o, ws, "conv-1")
	reason := conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID))
	if !strings.Contains(reason, "active") || !strings.Contains(reason, task.ID) || !strings.Contains(reason, task.TmuxSession) {
		t.Fatalf("reason %q, want it to say active and name the task and its session", reason)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Fatalf("status %q, want active", got)
	}
}

// A session killed outside Loomux (or a target rebooted): archive checks
// and goes ahead. A task taken over or at a prompt counts like any open
// task: only its session decides.
func TestArchiveWorkspace_SessionsGone(t *testing.T) {
	for _, status := range []registry.TaskStatus{registry.TaskStatusRunning, registry.TaskStatusAwaitingInput,
		registry.TaskStatusNeedsAttention, registry.TaskStatusHumanTakeover} {
		t.Run(string(status), func(t *testing.T) {
			store, ws, exec, _, o := setup(t)
			ctx := context.Background()
			task := awaitingTask(t, store, o, ws, "conv-1")
			task.Status = status
			if err := store.UpdateTask(ctx, task); err != nil {
				t.Fatalf("UpdateTask: %v", err)
			}
			conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID))
			if err := exec.KillSession(ctx, task.TmuxSession); err != nil {
				t.Fatalf("KillSession: %v", err)
			}
			if err := o.ArchiveWorkspace(ctx, ws.ID); err != nil {
				t.Fatalf("archive with the session gone: %v", err)
			}
			if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusArchived {
				t.Fatalf("status %q, want archived", got)
			}
			if got := taskStatus(t, store, task.ID); got != status {
				t.Fatalf("task status %q, want it left %q", got, status)
			}
		})
	}
}

// An unreachable target: archive is refused with a reason saying so,
// and the workspace stays active — unless every open task was reaped,
// which settles it without asking the target.
func TestArchiveWorkspace_UnreachableTarget(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	task := awaitingTask(t, store, o, ws, "conv-1")
	exec.unreachable = true

	if reason := conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID)); !strings.Contains(reason, "can't be reached") {
		t.Fatalf("reason %q, want it to say the target can't be reached", reason)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Fatalf("status %q, want active", got)
	}

	if err := store.SetTaskReapedAt(ctx, task.ID, time.Now().UTC()); err != nil {
		t.Fatalf("SetTaskReapedAt: %v", err)
	}
	if err := o.ArchiveWorkspace(ctx, ws.ID); err != nil {
		t.Fatalf("archive with its only open task reaped: %v", err)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusArchived {
		t.Fatalf("status %q, want archived", got)
	}
}

// A workspace active with no open task at all (its tasks ended in ways
// that didn't clear it) archives without asking the target.
func TestArchiveWorkspace_ActiveWithNoOpenTask(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	ws.Status = registry.WorkspaceStatusActive
	if err := store.UpdateWorkspace(ctx, ws); err != nil {
		t.Fatalf("UpdateWorkspace: %v", err)
	}
	exec.unreachable = true
	if err := o.ArchiveWorkspace(ctx, ws.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusArchived {
		t.Fatalf("status %q, want archived", got)
	}
}

// A task launched in the workspace while archive checks its sessions
// is kept: the archive is refused, not written over the launch.
func TestArchiveWorkspace_LaunchDuringCheck(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	stale := awaitingTask(t, store, o, ws, "conv-1")
	if err := exec.KillSession(ctx, stale.TmuxSession); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	// LastUsedAt is stamped at Launch: make sure the next one differs.
	time.Sleep(2 * time.Millisecond)
	launched := false
	exec.onHasSession = func() {
		if launched {
			return
		}
		launched = true
		if _, err := o.Launch(ctx, ws.ID, "conv-2", registry.TaskKindAgent, "claude-code", "claude"); err != nil {
			t.Errorf("Launch: %v", err)
		}
	}
	conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID))
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Fatalf("status %q, want active (the launch kept)", got)
	}
}

// The reaper's sweep sets idle an active workspace none of whose
// sessions runs, keeps one with a running session active, and leaves
// the tasks as they are.
func TestReaper_Sweep_SettlesStaleActiveWorkspaces(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	stale := siblingWorkspace(t, store, ws)
	liveTask := awaitingTask(t, store, o, ws, "conv-live")
	goneTask := awaitingTask(t, store, o, stale, "conv-gone")
	if err := exec.KillSession(ctx, goneTask.TmuxSession); err != nil {
		t.Fatalf("KillSession: %v", err)
	}

	var logs []string
	orchestrator.NewReaper(o, 0, orchestrator.WithReaperLogger(func(f string, a ...any) {
		logs = append(logs, f)
	})).Sweep(ctx)

	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Errorf("workspace with a running session: status %q, want active", got)
	}
	if got := workspaceStatus(t, store, stale.ID); got != registry.WorkspaceStatusIdle {
		t.Errorf("workspace with its session gone: status %q, want idle", got)
	}
	for _, task := range []*registry.Task{liveTask, goneTask} {
		if got := taskStatus(t, store, task.ID); got != registry.TaskStatusAwaitingInput {
			t.Errorf("task %s status %q, want it left awaiting-input", task.ID, got)
		}
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "idle") {
		t.Errorf("logs = %q, want one line about setting a workspace idle", logs)
	}
}

// Reaping a workspace's last session makes it idle in the same sweep.
func TestReaper_Sweep_IdleOnceLastSessionReaped(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task := awaitingTask(t, store, o, ws, "conv-1")
	later := time.Now().Add(48 * time.Hour)
	orchestrator.NewReaper(o, 24*time.Hour, orchestrator.WithReaperLogger(func(string, ...any) {}),
		orchestrator.WithReaperClock(func() time.Time { return later })).Sweep(ctx)
	if reapedAt(t, store, task.ID) == nil {
		t.Fatal("the idle task wasn't reaped")
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusIdle {
		t.Fatalf("status %q, want idle once its last session was reaped", got)
	}
}

// A target that can't be reached keeps its workspaces active, without a
// log line per workspace every sweep.
func TestReaper_Sweep_UnreachableTargetKeepsActive(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	sib := siblingWorkspace(t, store, ws)
	awaitingTask(t, store, o, ws, "conv-1")
	awaitingTask(t, store, o, sib, "conv-2")
	exec.unreachable = true

	var logs []string
	orchestrator.NewReaper(o, 0, orchestrator.WithReaperLogger(func(f string, a ...any) {
		logs = append(logs, f)
	})).Sweep(ctx)
	for _, id := range []string{ws.ID, sib.ID} {
		if got := workspaceStatus(t, store, id); got != registry.WorkspaceStatusActive {
			t.Errorf("workspace %s: status %q, want active", id, got)
		}
	}
	if len(logs) != 0 {
		t.Errorf("logs = %q, want none: an unreachable target is the health probe's to report", logs)
	}
}

// ---- PR #574 review round 1 ----

// hookStore runs inApply inside UpdateWorkspaceIf's transaction, between
// its read and its write: a deterministic point for a concurrent writer.
type hookStore struct {
	registry.Store
	inApply func()
	// afterGet runs once, after a GetWorkspace of afterGetID returns.
	afterGet   func()
	afterGetID string
}

func (h *hookStore) GetWorkspace(ctx context.Context, id string) (*registry.Workspace, error) {
	w, err := h.Store.GetWorkspace(ctx, id)
	if hook := h.afterGet; hook != nil && id == h.afterGetID {
		h.afterGet = nil
		hook()
	}
	return w, err
}

func (h *hookStore) UpdateWorkspaceIf(ctx context.Context, id string, apply func(*registry.Workspace) error) error {
	return h.Store.UpdateWorkspaceIf(ctx, id, func(w *registry.Workspace) error {
		if hook := h.inApply; hook != nil {
			h.inApply = nil
			hook()
		}
		return apply(w)
	})
}

// A launch whose final write lands while an archive holds its read-check-
// write transaction can't be overwritten by it, nor undo it: the archive
// commits first, and the launch then finds the workspace archived, stops
// the session it started and fails its task. No session is left running
// in an archived workspace.
func TestArchiveWorkspace_LaunchWriteDuringArchiveTransaction(t *testing.T) {
	base, ws, exec, _, _ := setup(t)
	store := &hookStore{Store: base}
	o := orchestrator.New(store, exec.factory(), detectortest.NewManualDetector())
	ctx := context.Background()
	stale := awaitingTask(t, store, o, ws, "conv-1")
	if err := exec.KillSession(ctx, stale.TmuxSession); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	done := make(chan error, 1)
	var launched *registry.Task
	started := false
	store.inApply = func() {
		started = true
		go func() {
			task, err := o.Launch(ctx, ws.ID, "conv-2", registry.TaskKindAgent, "claude-code", "claude")
			launched = task
			done <- err
		}()
		time.Sleep(300 * time.Millisecond) // the launch reaches its workspace write and waits on the lock
	}
	archiveErr := o.ArchiveWorkspace(ctx, ws.ID)
	if !started {
		t.Fatal("the archive didn't write through UpdateWorkspaceIf: its check and write aren't one transaction")
	}
	var launchErr error
	select {
	case launchErr = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the launch never finished")
	}
	// Either the archive saw the launch registered and refused (the launch
	// then runs in an active workspace), or it committed first and the
	// launch refused. Never an archived workspace with a session running.
	status := workspaceStatus(t, store, ws.ID)
	switch {
	case archiveErr != nil:
		conflictReason(t, archiveErr)
		if launchErr != nil || status != registry.WorkspaceStatusActive {
			t.Fatalf("archive refused, but launch err %v and status %q", launchErr, status)
		}
		return
	case status != registry.WorkspaceStatusArchived:
		t.Fatalf("archive succeeded but status %q", status)
	case launchErr == nil:
		t.Fatal("the launch succeeded into an archived workspace")
	}
	if launched != nil {
		if alive, _ := exec.HasSession(ctx, launched.TmuxSession); alive {
			t.Error("the launch's session still runs in an archived workspace")
		}
		if got := taskStatus(t, store, launched.ID); got != registry.TaskStatusFailed {
			t.Errorf("launched task %q, want failed", got)
		}
	}
}

// A launch between creating its task and starting its session counts as
// live: an archive in that gap answers 409 instead of archiving under it.
func TestArchiveWorkspace_LaunchBeforeItsSessionStarts(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	stale := awaitingTask(t, store, o, ws, "conv-1") // makes the workspace active
	if err := exec.KillSession(ctx, stale.TmuxSession); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	var archiveErr error
	exec.onNewSession = func() { archiveErr = o.ArchiveWorkspace(ctx, ws.ID) }
	if _, err := o.Launch(ctx, ws.ID, "conv-2", registry.TaskKindAgent, "claude-code", "claude"); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if reason := conflictReason(t, archiveErr); !strings.Contains(reason, "starting") {
		t.Errorf("archive refused with %q, want the starting task named", reason)
	}
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Errorf("status %q, want active", got)
	}
}

// A session check tmux couldn't answer (not "unreachable", e.g. tmux
// missing) is not "the session is gone": archive refuses and the sweep
// leaves the workspace active.
func TestStaleActive_SessionCheckErrorIsNotGone(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	awaitingTask(t, store, o, ws, "conv-1")
	exec.hasSessionErr = errors.New("targets: remote tmux has-session: sh: tmux: not found")
	conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID))
	orchestrator.NewReaper(o, 0, orchestrator.WithReaperLogger(func(string, ...any) {})).Sweep(ctx)
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Errorf("status %q, want active: the session wasn't seen gone", got)
	}
}

// After a target is found unreachable, its other workspaces that need no
// look at it (no open task) are still settled in the same sweep.
func TestReaper_Sweep_UnreachableTargetStillSettlesTargetFreeWorkspaces(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	awaitingTask(t, store, o, ws, "conv-1")
	free := &registry.Workspace{ID: uuid.NewString(), Name: "zzz-free-" + t.Name(), Path: "/fixture/free",
		TargetID: ws.TargetID, Status: registry.WorkspaceStatusActive}
	if err := store.CreateWorkspace(ctx, free); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	exec.unreachable = true
	orchestrator.NewReaper(o, 0, orchestrator.WithReaperLogger(func(string, ...any) {})).Sweep(ctx)
	if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
		t.Errorf("workspace with an open task: %q, want active (target down)", got)
	}
	if got := workspaceStatus(t, store, free.ID); got != registry.WorkspaceStatusIdle {
		t.Errorf("workspace with no open task: %q, want idle (no target look needed)", got)
	}
}

// ---- PR #574 review round 2 ----

// A task's end never writes back a row read earlier: an archive that won
// the race stands (Complete, FinishCommand and failTask set idle only an
// active workspace, on the row as it is).
func TestTaskEnd_DoesNotUndoAnArchive(t *testing.T) {
	for _, end := range []string{"complete", "fail"} {
		t.Run(end, func(t *testing.T) {
			store, ws, _, _, o := setup(t)
			ctx := context.Background()
			task, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude")
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			cur, err := store.GetWorkspace(ctx, ws.ID)
			if err != nil {
				t.Fatal(err)
			}
			cur.Status = registry.WorkspaceStatusArchived // the archive won
			if err := store.UpdateWorkspace(ctx, cur); err != nil {
				t.Fatal(err)
			}
			switch end {
			case "complete":
				err = o.Complete(ctx, task.ID, registry.TaskStatusRunning, "done")
			case "fail":
				err = o.Fail(ctx, task.ID, registry.TaskStatusRunning, registry.TaskFailure{Reason: "x"})
			}
			if err != nil {
				t.Fatalf("%s: %v", end, err)
			}
			if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusArchived {
				t.Errorf("after %s: status %q, want archived", end, got)
			}
		})
	}
}

// The launch's backstop: a workspace found archived at the final write
// whose new session can't be stopped keeps its task running and visible,
// not failed and hidden.
func TestLaunch_ArchivedAtTheEndAndKillFails_TaskStaysVisible(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	exec.onNewSession = func() {
		cur, err := store.GetWorkspace(ctx, ws.ID)
		if err != nil {
			t.Error(err)
			return
		}
		cur.Status = registry.WorkspaceStatusArchived // bypassing the orchestrator
		if err := store.UpdateWorkspace(ctx, cur); err != nil {
			t.Error(err)
		}
		exec.killErr = errors.New("targets: unreachable")
	}
	task, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude")
	if err == nil {
		t.Fatal("Launch succeeded into a workspace archived meanwhile")
	}
	if task == nil {
		t.Fatal("no task returned")
	}
	if got := taskStatus(t, store, task.ID); got == registry.TaskStatusFailed {
		t.Errorf("task %q: an unstopped session's task was hidden as failed", got)
	}
}

// A launch into an already archived workspace is refused before anything
// is created.
func TestLaunch_IntoAnArchivedWorkspaceIsRefused(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	if err := o.ArchiveWorkspace(ctx, ws.ID); err != nil {
		t.Fatalf("ArchiveWorkspace: %v", err)
	}
	if _, err := o.Launch(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "claude"); err == nil {
		t.Fatal("Launch into an archived workspace succeeded")
	}
	exec.mu.Lock()
	n := len(exec.sessions)
	exec.mu.Unlock()
	tasks, _ := store.ListTasksByWorkspace(ctx, ws.ID)
	if n != 0 || len(tasks) != 0 {
		t.Errorf("sessions %d, tasks %d; want none", n, len(tasks))
	}
}

// The stale-provisioning sweep marks a workspace failed only if it is
// still the provisioning it judged stale, on the row as it is now: a
// provisioning that finished (or an archive) after the sweep's read stands.
func TestReaper_Sweep_StaleProvisioningDoesNotOverwriteANewerStatus(t *testing.T) {
	base, ws, exec, _, _ := setup(t)
	store := &hookStore{Store: base}
	o := orchestrator.New(store, exec.factory(), detectortest.NewManualDetector())
	ctx := context.Background()
	stale := newProvisioningWorkspace(t, base, ws.TargetID, "stale")
	store.afterGetID = stale.ID
	store.afterGet = func() {
		cur, err := base.GetWorkspace(ctx, stale.ID)
		if err != nil {
			t.Error(err)
			return
		}
		cur.Status = registry.WorkspaceStatusIdle // the recipe finished just now
		cur.Path = "/srv/stale"
		if err := base.UpdateWorkspace(ctx, cur); err != nil {
			t.Error(err)
		}
	}
	now := stale.CreatedAt.Add(2 * time.Hour)
	reaper := orchestrator.NewReaper(o, time.Hour,
		orchestrator.WithReaperLogger(func(string, ...any) {}),
		orchestrator.WithStaleProvisioningAfter(time.Hour),
		orchestrator.WithReaperClock(func() time.Time { return now }))
	reaper.Sweep(ctx)
	if store.afterGet != nil {
		t.Fatal("the sweep never read the stale workspace")
	}
	if got := workspaceStatus(t, base, stale.ID); got != registry.WorkspaceStatusIdle {
		t.Errorf("status %q, want idle (the provisioning that finished stands)", got)
	}
}
