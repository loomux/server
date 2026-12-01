package router_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/credentials"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/routertest"
	"github.com/Loomux/server/targets"
)

// LOOM-326: the duplicate-task heal fails an extra task and then tears
// its pane down. Reaped_at must be set only once the pane is confirmed
// gone or was actually killed — not while its check or kill failed and
// the agent may still be running, untracked. These tests drive the heal
// through a real dispatch with two active tasks in one conversation.

// healExecutor wraps the shared fakeExecutor with per-session failure
// hooks, so a test can fail exactly the extra task's HasSession or
// KillSession without touching the shared fake's constant knobs.
type healExecutor struct {
	targets.TargetExecutor
	hasSessionErr func(session string) error
	killErr       func(session string) error
}

func (e *healExecutor) HasSession(ctx context.Context, session string) (bool, error) {
	if e.hasSessionErr != nil {
		if err := e.hasSessionErr(session); err != nil {
			return false, err
		}
	}
	return e.TargetExecutor.HasSession(ctx, session)
}

func (e *healExecutor) KillSession(ctx context.Context, session string) error {
	if e.killErr != nil {
		if err := e.killErr(session); err != nil {
			return err
		}
	}
	return e.TargetExecutor.KillSession(ctx, session)
}

type healHarness struct {
	store registry.Store
	exec  *fakeExecutor
	wrap  *healExecutor
	r     *router.Router
	model *routertest.StubRoutingModel
	ws    *registry.Workspace
	// failLookupOnceExtraFailed arms the executor factory to fail its
	// first lookup made after extra's row reads failed. The heal fails
	// the extra (a store write) and then resolves its executor, so that
	// lookup is the extra's own — without depending on how many or in
	// what order factory calls happen around it.
	failLookupOnceExtraFailed func(extraID string)
}

func healSetup(t *testing.T) *healHarness {
	t.Helper()
	store := newTestStore(t)
	inner := newFakeExecutor()
	wrap := &healExecutor{TargetExecutor: inner}
	factoryFailFor := ""
	factory := func(*registry.Target) (targets.TargetExecutor, error) {
		if factoryFailFor != "" {
			t, err := store.GetTask(context.Background(), factoryFailFor)
			if err == nil && t.Status == registry.TaskStatusFailed {
				factoryFailFor = ""
				return nil, errors.New("targets: test lookup failure")
			}
		}
		return wrap, nil
	}
	agentTypes := shortIdleAgentTypes("claude")
	markerDir := t.TempDir()
	detector := completion.NewDetector(store, factory, agentTypes.CompletionConfig(), markerDir,
		completion.WithUnreachableGrace(100*time.Millisecond), completion.WithPollInterval(20*time.Millisecond))
	orch := orchestrator.New(store, factory, detector)
	model := &routertest.StubRoutingModel{}
	r := router.New(store, orch, factory, credentials.NewResolver(store), agentTypes, model, markerDir)
	ws := createFixtureWorkspace(t, store)
	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "still working", Done: false}, nil
	}
	return &healHarness{store: store, exec: inner, wrap: wrap, r: r, model: model, ws: ws,
		failLookupOnceExtraFailed: func(extraID string) { factoryFailFor = extraID }}
}

// duplicate dispatches conv-1 once (its task is left awaiting input),
// then adds a second active task for the same conversation with a live
// pane: a manually made row plus a session the fake executor tracks.
// The row is the newest, so the heal keeps it and retires the real one.
func (h *healHarness) duplicate(t *testing.T) (extra *registry.Task) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.r.Dispatch(ctx, "conv-1", "first"); err != nil {
		t.Fatalf("first Dispatch: %v", err)
	}
	tasks, err := h.store.ListTasksByWorkspace(ctx, h.ws.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListTasksByWorkspace = %+v, %v; want exactly the first turn's task", tasks, err)
	}
	extra = tasks[0]

	const dupSession = "heal-dup-pane"
	if err := h.exec.NewSession(ctx, dupSession, "", "claude"); err != nil {
		t.Fatalf("NewSession (the duplicate's pane): %v", err)
	}
	dup := &registry.Task{ID: uuid.NewString(), WorkspaceID: h.ws.ID, Kind: registry.TaskKindAgent,
		AgentType: "claude-code", TmuxSession: dupSession, Status: registry.TaskStatusRunning,
		ConversationID: "conv-1"}
	if err := h.store.CreateTask(ctx, dup); err != nil {
		t.Fatalf("CreateTask (the duplicate): %v", err)
	}
	return extra
}

// healDispatch dispatches conv-1 again: findActiveTask now sees two
// active tasks and heals them.
func (h *healHarness) healDispatch(t *testing.T) {
	t.Helper()
	if _, err := h.r.Dispatch(context.Background(), "conv-1", "second"); err != nil {
		t.Fatalf("healing Dispatch: %v", err)
	}
}

// assertExtra checks the retired task's state after the heal: reaped
// only when its pane is gone, still failed in every case.
func assertExtra(t *testing.T, store registry.Store, exec *fakeExecutor, extra *registry.Task, wantReaped bool) {
	t.Helper()
	ctx := context.Background()
	got, err := store.GetTask(ctx, extra.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Status != registry.TaskStatusFailed {
		t.Errorf("extra task Status = %q, want failed (it must stop counting as a duplicate)", got.Status)
	}
	if wantReaped && got.ReapedAt == nil {
		t.Errorf("extra task ReapedAt = nil, want set: its pane is gone")
	}
	if !wantReaped && got.ReapedAt != nil {
		t.Errorf("extra task ReapedAt = %v, want nil: its pane couldn't be confirmed gone", *got.ReapedAt)
	}
	alive, err := exec.HasSession(ctx, extra.TmuxSession)
	if err != nil {
		t.Fatalf("HasSession (the extra task's pane): %v", err)
	}
	if wantReaped && alive {
		t.Error("the extra task's pane is still alive after a reaped heal")
	}
	if !wantReaped && !alive {
		t.Error("the extra task's pane was torn down while the heal couldn't confirm or make it gone")
	}
}

// LOOM-326: an executor lookup error must leave the extra task failed
// but unreaped, its pane untouched — an agent may still be running in
// it, and reaping it now would make that pane invisible.
func TestHeal_ExecutorLookupError_NotReaped(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	h.failLookupOnceExtraFailed(extra.ID)
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, false)
}

// LOOM-326: a HasSession error is not tmux's "absent" answer — tmux
// couldn't be asked. The pane is left as it is and the task stays
// unreaped.
func TestHeal_HasSessionError_NotReaped(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	h.wrap.hasSessionErr = func(session string) error {
		if session == extra.TmuxSession {
			return errors.New("targets: tmux has-session: connection lost (test)")
		}
		return nil
	}
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, false)
}

// LOOM-326: a failed KillSession leaves the pane running: not reaped.
func TestHeal_KillSessionError_NotReaped(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	h.wrap.killErr = func(session string) error {
		if session == extra.TmuxSession {
			return errors.New("targets: tmux kill-session: connection lost (test)")
		}
		return nil
	}
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, false)
}

// LOOM-326: a kill that races the pane's own end — tmux answers
// "can't find session" — is not a failed kill when tmux, re-asked,
// confirms the pane gone: the task is reapable like any confirmed-gone
// one, not left unreaped behind an Error log.
func TestHeal_KillRace_PaneVanished_Reaped(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	h.wrap.killErr = func(session string) error {
		if session != extra.TmuxSession {
			return nil
		}
		// The pane ends as the kill is issued: it is gone by the time
		// the heal re-asks, and tmux's answer to the kill says so.
		if err := h.exec.KillSession(context.Background(), session); err != nil {
			t.Errorf("KillSession (the pane ending): %v", err)
		}
		return errors.New("targets: tmux kill-session: can't find session")
	}
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, true)
}

// LOOM-326: the pane already gone — tmux's own absent answer, a
// (false, nil) HasSession — is confirmed gone: reaped.
func TestHeal_SessionAbsent_Reaped(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	if err := h.exec.KillSession(context.Background(), extra.TmuxSession); err != nil {
		t.Fatalf("KillSession (out of band): %v", err)
	}
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, true)
}

// LOOM-326: the pane live and the kill succeeds: reaped.
func TestHeal_LivePaneKilled_Reaped(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, true)
}

// LOOM-326: the retry path. A heal that couldn't kill the pane leaves
// the task failed but unreaped; the next fresh launch in the workspace
// (any conversation — retireStalePanes, LOOM-117, runs before it and
// picks up failed, unreaped tasks) finishes the job. A continuation of
// the kept task doesn't retry: nothing launches.
func TestHeal_KillError_NextDispatch_RetriesReap(t *testing.T) {
	h := healSetup(t)
	extra := h.duplicate(t)
	h.wrap.killErr = func(session string) error {
		if session == extra.TmuxSession {
			return errors.New("targets: tmux kill-session: connection lost (test)")
		}
		return nil
	}
	h.healDispatch(t)
	assertExtra(t, h.store, h.exec, extra, false)

	h.wrap.killErr = nil
	if _, err := h.r.Dispatch(context.Background(), "conv-2", "a later turn, same workspace"); err != nil {
		t.Fatalf("retry Dispatch: %v", err)
	}
	assertExtra(t, h.store, h.exec, extra, true)
}
