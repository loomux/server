package router_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

// LOOM-325: healing a duplicate fails the extra task through the
// orchestrator, and a task's end used to set its workspace idle whatever
// else still ran in it. The surviving task keeps the workspace active.
func TestDispatch_DuplicateHealKeepsWorkspaceActive(t *testing.T) {
	store, exec, r, model := setup(t)
	ctx := context.Background()
	ws := createFixtureWorkspace(t, store)
	ws.Status = registry.WorkspaceStatusActive
	if err := store.UpdateWorkspace(ctx, ws); err != nil {
		t.Fatalf("UpdateWorkspace: %v", err)
	}

	var tasks []*registry.Task
	for i, live := range []bool{true, false} { // older one live, newer one's session gone
		task := &registry.Task{
			ID: uuid.NewString(), WorkspaceID: ws.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
			TmuxSession: "loomux-" + uuid.NewString(), Status: registry.TaskStatusAwaitingInput, ConversationID: "conv-1",
		}
		if err := store.CreateTask(ctx, task); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		if live {
			_ = exec.NewSession(ctx, task.TmuxSession, ws.Path, "claude")
		}
		tasks = append(tasks, task)
		if i == 0 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "ok"}, nil // not done: the kept task stays open
	}

	if _, err := r.Dispatch(ctx, "conv-1", "hi"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	kept, err := store.GetTask(ctx, tasks[0].ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	retired, err := store.GetTask(ctx, tasks[1].ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if kept.Status != registry.TaskStatusAwaitingInput || retired.Status != registry.TaskStatusFailed {
		t.Fatalf("kept = %s, retired = %s, want awaiting-input and failed", kept.Status, retired.Status)
	}
	got, err := store.GetWorkspace(ctx, ws.ID)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if got.Status != registry.WorkspaceStatusActive {
		t.Fatalf("workspace = %s, want active: task %s is still open in it", got.Status, kept.ID)
	}
}
