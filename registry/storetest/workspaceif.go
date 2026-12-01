package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/Loomux/server/registry"
)

// testUpdateWorkspaceIfWithTasks: apply sees the workspace as it is and
// its own tasks (no other workspace's), as they are; an error from apply
// writes nothing and comes back as it is (LOOM-325).
func testUpdateWorkspaceIfWithTasks(t *testing.T, s registry.Store) {
	ctx := context.Background()
	tasks := holdTasks(t, s, "wsif", 2)
	wsID := tasks[0].WorkspaceID
	ws, err := s.GetWorkspace(ctx, wsID)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	otherWS := &registry.Workspace{ID: "wsif-other-ws", Name: "wsif-other-ws", Path: "/other", TargetID: ws.TargetID,
		Status: registry.WorkspaceStatusIdle}
	if err := s.CreateWorkspace(ctx, otherWS); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	other := &registry.Task{ID: "wsif-other", WorkspaceID: otherWS.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
		TmuxSession: "loomux-wsif-other", Status: registry.TaskStatusRunning, ConversationID: "conv-wsif-other"}
	if err := s.CreateTask(ctx, other); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	tasks[1].Status = registry.TaskStatusCompleted
	if applied, err := s.TransitionTask(ctx, tasks[1], registry.TaskStatusAwaitingInput); err != nil || !applied {
		t.Fatalf("TransitionTask = %v, %v", applied, err)
	}

	refuse := errors.New("refused")
	err = s.UpdateWorkspaceIfWithTasks(ctx, wsID, func(w *registry.Workspace, ts []*registry.Task) error {
		if w.ID != wsID {
			t.Errorf("workspace = %s, want %s", w.ID, wsID)
		}
		got := map[string]registry.TaskStatus{}
		for _, tk := range ts {
			got[tk.ID] = tk.Status
		}
		want := map[string]registry.TaskStatus{
			tasks[0].ID: registry.TaskStatusAwaitingInput, tasks[1].ID: registry.TaskStatusCompleted,
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("tasks = %v, want %v", got, want)
		}
		w.Status = registry.WorkspaceStatusArchived
		return refuse
	})
	if !errors.Is(err, refuse) {
		t.Fatalf("err = %v, want apply's", err)
	}
	if got, _ := s.GetWorkspace(ctx, wsID); got.Status == registry.WorkspaceStatusArchived {
		t.Fatal("a refused apply was written")
	}

	err = s.UpdateWorkspaceIfWithTasks(ctx, wsID, func(w *registry.Workspace, _ []*registry.Task) error {
		w.Status = registry.WorkspaceStatusActive
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateWorkspaceIfWithTasks: %v", err)
	}
	if got, _ := s.GetWorkspace(ctx, wsID); got.Status != registry.WorkspaceStatusActive {
		t.Fatalf("workspace = %s, want active", got.Status)
	}

	err = s.UpdateWorkspaceIfWithTasks(ctx, "no-such-workspace", func(*registry.Workspace, []*registry.Task) error { return nil })
	if !errors.Is(err, registry.ErrNotFound) {
		t.Fatalf("unknown workspace: err = %v, want ErrNotFound", err)
	}
}

// testUpdateWorkspaceIfWithTasksConcurrent: tasks ending at once, each
// then setting the workspace idle only when none of its tasks is still
// open, leave it idle exactly once, at the last end, and not active.
// It doesn't pin that the tasks are read in the write's transaction:
// each end commits before its check, so a read outside it would see the
// others' ends too. An end against a launch does; the sqlite store's
// TestUpdateWorkspaceIfWithTasks_LaunchCantLandBetweenReadAndWrite
// pins that.
func testUpdateWorkspaceIfWithTasksConcurrent(t *testing.T, s registry.Store) {
	ctx := context.Background()
	const n = 8
	tasks := holdTasks(t, s, "wsif-conc", n)
	wsID := tasks[0].WorkspaceID
	if err := s.UpdateWorkspaceIfWithTasks(ctx, wsID, func(w *registry.Workspace, _ []*registry.Task) error {
		w.Status = registry.WorkspaceStatusActive
		return nil
	}); err != nil {
		t.Fatalf("set active: %v", err)
	}

	errNoChange := errors.New("no change")
	var mu sync.Mutex
	idled := 0
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task.Status = registry.TaskStatusCompleted
			if applied, err := s.TransitionTask(ctx, task, registry.TaskStatusAwaitingInput); err != nil || !applied {
				t.Errorf("TransitionTask %s = %v, %v", task.ID, applied, err)
				return
			}
			err := s.UpdateWorkspaceIfWithTasks(ctx, wsID, func(w *registry.Workspace, ts []*registry.Task) error {
				if w.Status != registry.WorkspaceStatusActive {
					return errNoChange
				}
				for _, tk := range ts {
					if tk.Status != registry.TaskStatusCompleted {
						return errNoChange
					}
				}
				w.Status = registry.WorkspaceStatusIdle
				return nil
			})
			switch {
			case errors.Is(err, errNoChange):
			case err != nil:
				t.Errorf("UpdateWorkspaceIfWithTasks: %v", err)
			default:
				mu.Lock()
				idled++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if idled != 1 {
		t.Errorf("idle written %d times, want once", idled)
	}
	if got, _ := s.GetWorkspace(ctx, wsID); got.Status != registry.WorkspaceStatusIdle {
		t.Errorf("workspace = %s, want idle once every task ended", got.Status)
	}
}
