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
