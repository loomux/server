package orchestrator_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
)

// LOOM-351: a one-shot is recorded without a session, ends with its
// output, and nothing asks the target about a session it never had:
// reaping marks it reaped, takeover refuses it.
func TestOneShot_Lifecycle(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	// Any session call would fail the test through this.
	exec.unreachable = true

	task, err := o.StartOneShot(ctx, ws.ID, "conv-1", "codex", "os-1", orchestrator.WithPersona("reviewer"))
	if err != nil {
		t.Fatalf("StartOneShot: %v", err)
	}
	if task.Kind != registry.TaskKindOneShot || task.TmuxSession != "" || task.Status != registry.TaskStatusRunning || task.Persona != "reviewer" {
		t.Fatalf("task = %+v", task)
	}
	if got, _ := store.GetWorkspace(ctx, ws.ID); got.Status != registry.WorkspaceStatusActive {
		t.Errorf("workspace = %s while it runs, want active", got.Status)
	}
	if _, err := o.Takeover(ctx, orchestrator.TakeoverRequest{TaskID: task.ID, SessionID: "session-1"}); !errors.Is(err, orchestrator.ErrNoPane) {
		t.Errorf("Takeover = %v, want ErrNoPane", err)
	}

	if err := o.FinishOneShot(ctx, task.ID, registry.TaskStatusRunning, 0, "LGTM", ""); err != nil {
		t.Fatalf("FinishOneShot: %v", err)
	}
	got, _ := store.GetTask(ctx, task.ID)
	if got.Status != registry.TaskStatusCompleted || got.Output != "LGTM" || got.ExitCode == nil || *got.ExitCode != 0 || got.CompletedAt == nil {
		t.Errorf("finished task = %+v", got)
	}
	if err := o.Reap(ctx, task.ID); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if got, _ := store.GetTask(ctx, task.ID); got.ReapedAt == nil {
		t.Error("ReapedAt not set")
	}

	failed, err := o.StartOneShot(ctx, ws.ID, "conv-1", "codex", "os-2")
	if err != nil {
		t.Fatalf("StartOneShot: %v", err)
	}
	if err := o.FinishOneShot(ctx, failed.ID, registry.TaskStatusRunning, 3, "partial", "boom"); err != nil {
		t.Fatalf("FinishOneShot: %v", err)
	}
	got, _ = store.GetTask(ctx, failed.ID)
	if got.Status != registry.TaskStatusFailed || got.ErrorClass != registry.ErrorClassAgentExited || got.OutputTail != "boom" ||
		got.Output != "partial" || *got.ExitCode != 3 {
		t.Errorf("failed task = %+v", got)
	}
	if err := o.FinishOneShot(ctx, failed.ID, registry.TaskStatusRunning, 0, "", ""); !errors.Is(err, orchestrator.ErrStatusChanged) {
		t.Errorf("second FinishOneShot = %v, want ErrStatusChanged", err)
	}
}

// Archiving a workspace while a one-shot runs in it is refused, naming the
// task as a one-shot, not an empty session (review of #608).
func TestOneShot_ArchiveRefusedWhileItRuns(t *testing.T) {
	store, ws, exec, _, o := setup(t)
	ctx := context.Background()
	exec.unreachable = true // nothing asks about a session
	task, err := o.StartOneShot(ctx, ws.ID, "conv-1", "codex", "os-1")
	if err != nil {
		t.Fatalf("StartOneShot: %v", err)
	}
	reason := conflictReason(t, o.ArchiveWorkspace(ctx, ws.ID))
	if !strings.Contains(reason, "one-shot task "+task.ID) || strings.Contains(reason, "session") {
		t.Errorf("reason = %q, want it to name the one-shot task and no session", reason)
	}
	if got, _ := store.GetWorkspace(ctx, ws.ID); got.Status != registry.WorkspaceStatusActive {
		t.Errorf("workspace = %s, want active", got.Status)
	}
}
