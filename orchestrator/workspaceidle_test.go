package orchestrator_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/orchestrator/detectortest"
	"github.com/Loomux/server/registry"
)

// LOOM-325: a task's end (Complete, FinishCommand, Fail) set its
// workspace idle whenever the workspace was active, even while another
// task in it was still open: the workspace read idle with an agent still
// running in it.

// launchIn starts a task of kind in ws, as the router would.
func launchIn(t *testing.T, o *orchestrator.Orchestrator, ws *registry.Workspace, kind registry.TaskKind, conv string) *registry.Task {
	t.Helper()
	agentType, command := "claude-code", "claude"
	if kind == registry.TaskKindCommand {
		agentType, command = "", "true"
	}
	task, err := o.Launch(context.Background(), ws.ID, conv, kind, agentType, command)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	return task
}

// Each way a task ends leaves its workspace active while another task in
// it is still open, and sets it idle once the last one ends.
func TestTaskEnd_OtherOpenTaskKeepsWorkspaceActive(t *testing.T) {
	failure := registry.TaskFailure{Class: registry.ErrorClassInternal, Reason: "test"}
	for _, tc := range []struct {
		name string
		kind registry.TaskKind
		end  func(ctx context.Context, o *orchestrator.Orchestrator, task *registry.Task) error
	}{
		{"complete", registry.TaskKindAgent, func(ctx context.Context, o *orchestrator.Orchestrator, task *registry.Task) error {
			return o.Complete(ctx, task.ID, registry.TaskStatusRunning, "done")
		}},
		{"finish command", registry.TaskKindCommand, func(ctx context.Context, o *orchestrator.Orchestrator, task *registry.Task) error {
			return o.FinishCommand(ctx, task.ID, registry.TaskStatusRunning, 0)
		}},
		{"fail", registry.TaskKindAgent, func(ctx context.Context, o *orchestrator.Orchestrator, task *registry.Task) error {
			return o.Fail(ctx, task.ID, registry.TaskStatusRunning, failure)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, ws, _, _, o := setup(t)
			ctx := context.Background()
			first := launchIn(t, o, ws, tc.kind, "conv-1")
			last := launchIn(t, o, ws, tc.kind, "conv-2")

			if err := tc.end(ctx, o, first); err != nil {
				t.Fatalf("ending the first task: %v", err)
			}
			if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
				t.Fatalf("after the first task ended, workspace = %s, want active: task %s still runs in it", got, last.ID)
			}
			if err := tc.end(ctx, o, last); err != nil {
				t.Fatalf("ending the last task: %v", err)
			}
			if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusIdle {
				t.Fatalf("after the last task ended, workspace = %s, want idle", got)
			}
		})
	}
}

// Which other tasks count as open, keeping the workspace active when a
// task ends: any task in a status the router may still send to, unless
// it has been reaped (its session is gone).
func TestTaskEnd_OpenTaskDefinition(t *testing.T) {
	for _, tc := range []struct {
		status registry.TaskStatus
		reaped bool
		want   registry.WorkspaceStatus
	}{
		{registry.TaskStatusRunning, false, registry.WorkspaceStatusActive},
		{registry.TaskStatusAwaitingInput, false, registry.WorkspaceStatusActive},
		{registry.TaskStatusHumanTakeover, false, registry.WorkspaceStatusActive},
		{registry.TaskStatusNeedsAttention, false, registry.WorkspaceStatusActive},
		{registry.TaskStatusAwaitingInput, true, registry.WorkspaceStatusIdle},
		{registry.TaskStatusRunning, true, registry.WorkspaceStatusIdle},
		{registry.TaskStatusCompleted, false, registry.WorkspaceStatusIdle},
		{registry.TaskStatusFailed, false, registry.WorkspaceStatusIdle},
	} {
		name := string(tc.status)
		if tc.reaped {
			name += "-reaped"
		}
		t.Run(name, func(t *testing.T) {
			store, ws, _, _, o := setup(t)
			ctx := context.Background()
			other := launchIn(t, o, ws, registry.TaskKindAgent, "conv-other")
			if tc.status != registry.TaskStatusRunning {
				other.Status = tc.status
				if err := store.UpdateTask(ctx, other); err != nil {
					t.Fatalf("UpdateTask: %v", err)
				}
			}
			if tc.reaped {
				if err := store.SetTaskReapedAt(ctx, other.ID, time.Now().UTC()); err != nil {
					t.Fatalf("SetTaskReapedAt: %v", err)
				}
			}
			ending := launchIn(t, o, ws, registry.TaskKindAgent, "conv-1")
			if err := o.Complete(ctx, ending.ID, registry.TaskStatusRunning, "done"); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got := workspaceStatus(t, store, ws.ID); got != tc.want {
				t.Fatalf("other task %s (reaped %v): workspace = %s, want %s", tc.status, tc.reaped, got, tc.want)
			}
		})
	}
}

// idleWatchStore counts the committed writes that set a workspace idle,
// through either conditional update, and records each one made while a
// task in the workspace was still open right after it: a task doesn't
// reopen once ended, so one still open after the write was open at it.
type idleWatchStore struct {
	registry.Store
	mu       sync.Mutex
	idled    int
	tooEarly []string
}

func (s *idleWatchStore) UpdateWorkspaceIf(ctx context.Context, id string, apply func(*registry.Workspace) error) error {
	var to registry.WorkspaceStatus
	err := s.Store.UpdateWorkspaceIf(ctx, id, func(w *registry.Workspace) error {
		from := w.Status
		err := apply(w)
		if err == nil && from != w.Status {
			to = w.Status
		}
		return err
	})
	s.after(ctx, id, err, to)
	return err
}

func (s *idleWatchStore) UpdateWorkspaceIfWithTasks(ctx context.Context, id string, apply func(*registry.Workspace, []*registry.Task) error) error {
	var to registry.WorkspaceStatus
	err := s.Store.UpdateWorkspaceIfWithTasks(ctx, id, func(w *registry.Workspace, tasks []*registry.Task) error {
		from := w.Status
		err := apply(w, tasks)
		if err == nil && from != w.Status {
			to = w.Status
		}
		return err
	})
	s.after(ctx, id, err, to)
	return err
}

func (s *idleWatchStore) after(ctx context.Context, id string, err error, to registry.WorkspaceStatus) {
	if err != nil || to != registry.WorkspaceStatusIdle {
		return
	}
	tasks, lerr := s.Store.ListTasksByWorkspace(ctx, id)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idled++
	if lerr != nil {
		s.tooEarly = append(s.tooEarly, "list tasks: "+lerr.Error())
		return
	}
	for _, t := range tasks {
		switch t.Status {
		case registry.TaskStatusCompleted, registry.TaskStatusFailed:
		default:
			if t.ReapedAt == nil {
				s.tooEarly = append(s.tooEarly, fmt.Sprintf("task %s still %s", t.ID, t.Status))
			}
		}
	}
}

// Tasks ending at the same time, every way a task ends, leave their
// workspace idle exactly once, when the last one ends: never while
// another is still open, and never active with nothing open. Before
// LOOM-325 every round failed: the first end idled the workspace. It
// doesn't pin that the store reads the tasks in the write's transaction
// (ends racing ends can't tell); the sqlite store's
// TestUpdateWorkspaceIfWithTasks_LaunchCantLandBetweenReadAndWrite does,
// with an end racing a launch.
func TestTaskEnd_ConcurrentEndsIdleOnceAtTheLast(t *testing.T) {
	const rounds, perKind = 3, 2
	for round := range rounds {
		base, ws, exec, _, _ := setup(t)
		store := &idleWatchStore{Store: base}
		o := orchestrator.New(store, exec.factory(), detectortest.NewManualDetector())
		ctx := context.Background()
		type ender func() error
		var ends []ender
		for i := range perKind {
			agent := launchIn(t, o, ws, registry.TaskKindAgent, fmt.Sprintf("conv-c%d", i))
			failed := launchIn(t, o, ws, registry.TaskKindAgent, fmt.Sprintf("conv-f%d", i))
			command := launchIn(t, o, ws, registry.TaskKindCommand, fmt.Sprintf("conv-x%d", i))
			ends = append(ends,
				func() error { return o.Complete(ctx, agent.ID, registry.TaskStatusRunning, "done") },
				func() error {
					return o.Fail(ctx, failed.ID, registry.TaskStatusRunning,
						registry.TaskFailure{Class: registry.ErrorClassInternal, Reason: "test"})
				},
				func() error { return o.FinishCommand(ctx, command.ID, registry.TaskStatusRunning, 0) },
			)
		}
		if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusActive {
			t.Fatalf("round %d: workspace = %s after the launches, want active", round, got)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, end := range ends {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := end(); err != nil {
					t.Errorf("round %d: ending a task: %v", round, err)
				}
			}()
		}
		close(start)
		wg.Wait()

		if len(store.tooEarly) != 0 {
			t.Errorf("round %d: workspace set idle while tasks were still open: %v", round, store.tooEarly)
		}
		if store.idled != 1 {
			t.Errorf("round %d: idle written %d times, want once", round, store.idled)
		}
		if got := workspaceStatus(t, store, ws.ID); got != registry.WorkspaceStatusIdle {
			t.Errorf("round %d: workspace = %s once every task ended, want idle", round, got)
		}
	}
}
