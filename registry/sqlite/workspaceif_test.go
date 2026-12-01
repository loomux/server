package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Loomux/server/registry"
)

// LOOM-325: UpdateWorkspaceIfWithTasks reads the tasks it hands to apply
// in the same transaction as its write. Tasks ending against each other
// can't show that (each commits its own end before its check, so a read
// outside the transaction would see them too); a task's end against a
// launch can. Here the end's check reads the tasks, and right then a
// launch tries to land: a running task row, then the workspace set
// active (as orchestrator.LaunchWithID writes them). It must wait for the
// end's write to commit. Were the tasks read before the transaction, the
// launch would land in between, the check would miss its task, and the
// workspace would be written idle with that task running in it — never
// corrected, since the reaper settles only active workspaces.
func TestUpdateWorkspaceIfWithTasks_LaunchCantLandBetweenReadAndWrite(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "wsif.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	target := &registry.Target{ID: "t", Name: "t", Kind: registry.TargetKindLocal}
	if err := s.CreateTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	ws := &registry.Workspace{ID: "ws", Name: "ws", Path: "/ws", TargetID: target.ID, Status: registry.WorkspaceStatusActive}
	if err := s.CreateWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	ended := &registry.Task{ID: "ended", WorkspaceID: ws.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
		TmuxSession: "loomux-ended", Status: registry.TaskStatusCompleted, ConversationID: "conv-1"}
	if err := s.CreateTask(ctx, ended); err != nil {
		t.Fatal(err)
	}

	launched := make(chan error, 1)
	landedBetween := false
	s.afterTasksRead = func() {
		s.afterTasksRead = nil
		go func() {
			now := time.Now().UTC()
			task := &registry.Task{ID: "launched", WorkspaceID: ws.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
				TmuxSession: "loomux-launched", Status: registry.TaskStatusRunning, ConversationID: "conv-2", StartedAt: &now}
			if err := s.CreateTask(ctx, task); err != nil {
				launched <- err
				return
			}
			launched <- s.UpdateWorkspaceIf(ctx, ws.ID, func(w *registry.Workspace) error {
				w.Status = registry.WorkspaceStatusActive
				w.LastUsedAt = &now
				return nil
			})
		}()
		// Well under the 5s busy timeout, and long enough for an
		// uncontended launch to commit when nothing holds it off.
		select {
		case err := <-launched:
			landedBetween = true
			launched <- err
		case <-time.After(time.Second):
		}
	}

	errNoChange := errors.New("no change")
	err = s.UpdateWorkspaceIfWithTasks(ctx, ws.ID, func(w *registry.Workspace, tasks []*registry.Task) error {
		if w.Status != registry.WorkspaceStatusActive {
			return errNoChange
		}
		for _, tk := range tasks {
			if tk.Status != registry.TaskStatusCompleted && tk.Status != registry.TaskStatusFailed {
				return errNoChange
			}
		}
		w.Status = registry.WorkspaceStatusIdle
		return nil
	})
	if err != nil && !errors.Is(err, errNoChange) {
		t.Fatalf("UpdateWorkspaceIfWithTasks: %v", err)
	}
	select {
	case err := <-launched:
		if err != nil {
			t.Fatalf("launch: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the launch never finished")
	}

	if landedBetween {
		t.Error("the launch committed between the task read and the write")
	}
	got, err := s.GetWorkspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != registry.WorkspaceStatusActive {
		t.Errorf("workspace = %s with the launched task running in it, want active", got.Status)
	}
}
