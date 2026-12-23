package router_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/targets"
)

// TestDispatch_NotDone_KeepsTaskOpenForFollowUp is LOOM-13's core case
// (design spec §3 steps 2-3): when Relay says Done: false, Dispatch
// must NOT tear the task down — it stays AwaitingInput, its session
// stays alive, the workspace stays Active, and the rolling summary is
// still updated. A second Dispatch call for the same workspace +
// conversation must then find that same task and send the follow-up
// message into it via SendMessage, not launch a second session.
func TestDispatch_NotDone_KeepsTaskOpenForFollowUp(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)

	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "still working on it", Done: false}, nil
	}

	reply, err := r.Dispatch(context.Background(), "conv-1", "start the thing")
	if err != nil {
		t.Fatalf("Dispatch (turn 1): %v", err)
	}
	if reply != "still working on it" {
		t.Fatalf("reply = %q, want %q", reply, "still working on it")
	}

	if len(exec.sessions) != 1 {
		t.Fatalf("sessions = %+v, want exactly 1", exec.sessions)
	}
	var sess *fakeSession
	for _, s := range exec.sessions {
		sess = s
	}
	if !sess.alive {
		t.Fatal("session torn down after Done: false, want it left alive")
	}

	tasks, err := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("ListTasksByWorkspace = %+v, want exactly 1 task", tasks)
	}
	firstTaskID := tasks[0].ID
	if tasks[0].Status != registry.TaskStatusAwaitingInput {
		t.Fatalf("task Status = %q, want %q", tasks[0].Status, registry.TaskStatusAwaitingInput)
	}

	updatedWS, err := store.GetWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if updatedWS.RollingSummary != "still working on it" {
		t.Fatalf("RollingSummary = %q, want %q", updatedWS.RollingSummary, "still working on it")
	}
	if updatedWS.Status != registry.WorkspaceStatusActive {
		t.Fatalf("workspace Status = %q, want %q (not reverted to idle since the task isn't done)", updatedWS.Status, registry.WorkspaceStatusActive)
	}

	// Turn 2: same conversation + workspace. Relay now says Done: true.
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "all done", Done: true}, nil
	}

	reply, err = r.Dispatch(context.Background(), "conv-1", "keep going")
	if err != nil {
		t.Fatalf("Dispatch (turn 2): %v", err)
	}
	if reply != "all done" {
		t.Fatalf("reply = %q, want %q", reply, "all done")
	}

	// No new session was created — the follow-up went into the same one.
	if len(exec.sessions) != 1 {
		t.Fatalf("sessions = %+v, want still exactly 1 (no new session launched)", exec.sessions)
	}
	if !contains(sess.keys, "keep going") {
		t.Fatalf("session keys = %+v, want them to include the follow-up message %q", sess.keys, "keep going")
	}
	// Done completes the task but keeps its pane for a grace period
	// (LOOM-91); the finished-pane sweep tears it down later.
	if !sess.alive {
		t.Fatal("session torn down at Done: true, want it kept for the grace period")
	}

	tasks, err = store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ID != firstTaskID {
		t.Fatalf("ListTasksByWorkspace = %+v, want the same single task reused (id %q)", tasks, firstTaskID)
	}
	if tasks[0].Status != registry.TaskStatusCompleted {
		t.Fatalf("task Status = %q, want %q", tasks[0].Status, registry.TaskStatusCompleted)
	}

	updatedWS, err = store.GetWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if updatedWS.RollingSummary != "all done" {
		t.Fatalf("RollingSummary = %q, want %q", updatedWS.RollingSummary, "all done")
	}
	if updatedWS.Status != registry.WorkspaceStatusIdle {
		t.Fatalf("workspace Status = %q, want %q", updatedWS.Status, registry.WorkspaceStatusIdle)
	}
}

// TestDispatch_StaleSessionAfterReap_FallsBackToFreshLaunch is LOOM-16's
// core case: a task is left open (Done: false) same as any continuation,
// but by the time a follow-up message arrives its session is gone (idle
// reaped, crashed, manually killed — Dispatch can't tell which, and
// doesn't need to). Router must not error out or get stuck on the
// ambiguous-active-task guard; it fails the stale task and transparently
// launches a fresh one for the same conversation, so the conversation
// itself keeps working across a reap.
func TestDispatch_StaleSessionAfterReap_FallsBackToFreshLaunch(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)

	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "still working on it", Done: false}, nil
	}

	if _, err := r.Dispatch(context.Background(), "conv-1", "start the thing"); err != nil {
		t.Fatalf("Dispatch (turn 1): %v", err)
	}

	tasks, err := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("ListTasksByWorkspace = %+v, want exactly 1 task after turn 1", tasks)
	}
	staleTask := tasks[0]

	// Simulate the session vanishing out-of-band — exactly what
	// orchestrator.Reap does (tested directly at that layer); here we
	// only care that Router copes when it finds this state, regardless
	// of what caused it.
	if err := exec.KillSession(context.Background(), staleTask.TmuxSession); err != nil {
		t.Fatalf("KillSession (simulating a reap): %v", err)
	}

	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "picked back up", Done: true}, nil
	}

	reply, err := r.Dispatch(context.Background(), "conv-1", "keep going")
	if err != nil {
		t.Fatalf("Dispatch (turn 2, after simulated reap): %v", err)
	}
	if reply != "picked back up" {
		t.Fatalf("reply = %q, want %q", reply, "picked back up")
	}

	// A fresh session was launched — not a second attempt to use the
	// dead one.
	if len(exec.sessions) != 2 {
		t.Fatalf("sessions = %+v, want 2 (the dead one plus a fresh one)", exec.sessions)
	}

	tasks, err = store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace (after fallback): %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("ListTasksByWorkspace = %+v, want 2 tasks (the stale one plus a fresh one)", tasks)
	}
	var freshTask *registry.Task
	for _, tk := range tasks {
		if tk.ID == staleTask.ID {
			if tk.Status != registry.TaskStatusFailed {
				t.Fatalf("stale task Status = %q, want %q (so findActiveTask stops finding it)", tk.Status, registry.TaskStatusFailed)
			}
			continue
		}
		freshTask = tk
	}
	if freshTask == nil {
		t.Fatal("no second (fresh) task found")
	}
	if freshTask.Status != registry.TaskStatusCompleted {
		t.Fatalf("fresh task Status = %q, want %q (Done: true on turn 2)", freshTask.Status, registry.TaskStatusCompleted)
	}
	assertWaitClosed(t, store, staleTask.ID, registry.WaitAnswered)
}

// assertWaitClosed checks how taskID's one ended wait closed (LOOM-322).
func assertWaitClosed(t *testing.T, store registry.Store, taskID string, want registry.WaitCloseReason) {
	t.Helper()
	waits, _, err := store.ListWaits(context.Background(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("ListWaits: %v", err)
	}
	var got []registry.WaitCloseReason
	for _, w := range waits {
		if w.TaskID == taskID {
			got = append(got, w.CloseReason)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Errorf("task %s's ended waits closed as %q, want one, %q", taskID, got, want)
	}
}

// TestDispatch_DifferentConversation_DoesNotReuseAnOpenTask proves the
// active-task lookup is scoped by conversation, not just workspace: a
// second, unrelated conversation dispatching to the same workspace
// while an earlier one is still open must launch its own fresh task,
// not send its message into the other conversation's session.
func TestDispatch_DifferentConversation_DoesNotReuseAnOpenTask(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)

	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "still working", Done: false}, nil
	}

	if _, err := r.Dispatch(context.Background(), "conv-A", "hello"); err != nil {
		t.Fatalf("Dispatch (conv-A): %v", err)
	}
	if _, err := r.Dispatch(context.Background(), "conv-B", "hello"); err != nil {
		t.Fatalf("Dispatch (conv-B): %v", err)
	}

	if len(exec.sessions) != 2 {
		t.Fatalf("sessions = %+v, want 2 (one per conversation)", exec.sessions)
	}

	tasks, err := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("ListTasksByWorkspace = %+v, want 2 tasks", tasks)
	}
}

// TestDispatch_ActiveTaskUnderTakeover_RefusesRatherThanDoubleLaunch
// proves a message arriving for a conversation whose task is under
// human takeover cleanly refuses (surfacing orchestrator.ErrHumanTakeover)
// instead of silently launching a second, conflicting session.
func TestDispatch_ActiveTaskUnderTakeover_RefusesRatherThanDoubleLaunch(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)

	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "still working", Done: false}, nil
	}

	if _, err := r.Dispatch(context.Background(), "conv-1", "start the task"); err != nil {
		t.Fatalf("Dispatch (turn 1): %v", err)
	}
	if len(exec.sessions) != 1 {
		t.Fatalf("sessions = %+v, want exactly 1", exec.sessions)
	}

	tasks, err := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace: %v", err)
	}
	task := tasks[0]

	orch := orchestrator.New(store, exec.factory(), noopDetector{})
	if _, err := orch.Takeover(context.Background(), orchestrator.TakeoverRequest{TaskID: task.ID, SessionID: "sess-1"}); err != nil {
		t.Fatalf("Takeover: %v", err)
	}

	_, err = r.Dispatch(context.Background(), "conv-1", "keep going")
	if err == nil {
		t.Fatal("Dispatch while task is under human takeover: got nil error")
	}
	if !errors.Is(err, orchestrator.ErrHumanTakeover) {
		t.Fatalf("Dispatch err = %v, want it to wrap orchestrator.ErrHumanTakeover", err)
	}
	if len(exec.sessions) != 1 {
		t.Fatalf("sessions = %+v, want still exactly 1 (no second session launched)", exec.sessions)
	}
	// LOOM-77: a refusal under takeover is not a task failure — the human
	// still has it.
	stored, err := store.GetTask(context.Background(), task.ID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if stored.Status != registry.TaskStatusHumanTakeover {
		t.Fatalf("task status after a refused dispatch = %q, want still %q", stored.Status, registry.TaskStatusHumanTakeover)
	}
}

// LOOM-83: two active tasks for one conversation + workspace shouldn't
// be reachable, but if they ever are (data seeded another way, a past
// race) the next dispatch heals it instead of wedging the conversation:
// it keeps the newest task with a live session, and fails the other and
// kills its pane.
func TestDispatch_DuplicateActiveTasksHeal(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)

	var tasks []*registry.Task
	for i, live := range []bool{true, false} { // older one live, newer one's session gone
		task := &registry.Task{
			ID: uuid.NewString(), WorkspaceID: ws.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
			TmuxSession: "loomux-" + uuid.NewString(), Status: registry.TaskStatusAwaitingInput, ConversationID: "conv-1",
		}
		if err := store.CreateTask(context.Background(), task); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		if live {
			_ = exec.NewSession(context.Background(), task.TmuxSession, ws.Path, "claude")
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
		return router.RelayResult{Reply: "ok"}, nil
	}

	if _, err := r.Dispatch(context.Background(), "conv-1", "hi"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	kept, _ := store.GetTask(context.Background(), tasks[0].ID)
	retired, _ := store.GetTask(context.Background(), tasks[1].ID)
	if kept.Status != registry.TaskStatusAwaitingInput {
		t.Errorf("live task = %s, want it kept and used", kept.Status)
	}
	if !contains(exec.sessionFor(kept.TmuxSession).keys, "hi") {
		t.Error("the message didn't go to the kept task's pane")
	}
	if retired.Status != registry.TaskStatusFailed || retired.ReapedAt == nil {
		t.Errorf("duplicate = %s (reaped %v), want failed and reaped", retired.Status, retired.ReapedAt)
	}
	all, _ := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if len(all) != 2 {
		t.Errorf("tasks = %d, want no new launch", len(all))
	}
	// The reply went to the other task (LOOM-322).
	assertWaitClosed(t, store, retired.ID, registry.WaitEnded)
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}

// noopDetector never signals — unused by this test beyond satisfying
// orchestrator.New's constructor, since Takeover doesn't touch it.
type noopDetector struct{}

func (noopDetector) Wait(ctx context.Context, task *registry.Task) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestDispatch_AgentDiedBetweenTurns_FallsBackToFreshLaunch: since panes
// outlive their process (remain-on-exit, LOOM-71), an agent that exited
// after a turn leaves a session that still exists but is dead. That must
// count as gone — the stale task failed, its dead pane killed, a fresh
// launch made — not have the next message typed into a dead pane.
func TestDispatch_AgentDiedBetweenTurns_FallsBackToFreshLaunch(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)
	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "turn done", Done: false}, nil
	}
	if _, err := r.Dispatch(context.Background(), "conv-1", "start the task"); err != nil {
		t.Fatalf("Dispatch (turn 1): %v", err)
	}
	tasks, _ := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if len(tasks) != 1 {
		t.Fatalf("tasks after turn 1 = %+v", tasks)
	}
	dead := tasks[0]

	// The first session's process has since exited; a fresh one won't.
	deadSession := dead.TmuxSession
	exec.mu.Lock()
	exec.sessions[deadSession].command = "dead-agent"
	exec.mu.Unlock()
	exec.paneExit = func(command string) *targets.PaneExit {
		if command == "dead-agent" {
			return &targets.PaneExit{Status: 0, Output: "bye"}
		}
		return nil
	}

	if _, err := r.Dispatch(context.Background(), "conv-1", "keep going"); err != nil {
		t.Fatalf("Dispatch (turn 2): %v", err)
	}
	if s := exec.sessionFor(deadSession); s.alive || len(s.keys) != 1 {
		t.Errorf("dead session: alive=%v keys=%v; want it killed, with turn 2 never typed into it", s.alive, s.keys)
	}
	tasks, _ = store.ListTasksByWorkspace(context.Background(), ws.ID)
	if len(tasks) != 2 {
		t.Fatalf("tasks after turn 2 = %+v, want the dead one plus a fresh one", tasks)
	}
	for _, tk := range tasks {
		if tk.ID == dead.ID && tk.Status != registry.TaskStatusFailed {
			t.Errorf("dead task status = %q, want failed", tk.Status)
		}
	}
}

// LOOM-267: the refusal names who holds the task, so a client can show
// it (the dispatch job's error is its text), and is classed held.
func TestDispatch_HeldTaskRefusalNamesTheHolder(t *testing.T) {
	store, exec, r, model := setup(t)
	ws := createFixtureWorkspace(t, store)
	model.DecideFunc = func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
	}
	model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
		return router.RelayResult{Reply: "still working", Done: false}, nil
	}
	if _, err := r.Dispatch(context.Background(), "conv-1", "start the task"); err != nil {
		t.Fatalf("Dispatch (turn 1): %v", err)
	}
	tasks, err := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("ListTasksByWorkspace = %v, %v", tasks, err)
	}
	orch := orchestrator.New(store, exec.factory(), noopDetector{})
	if _, err := orch.Takeover(context.Background(), orchestrator.TakeoverRequest{TaskID: tasks[0].ID, SessionID: "sess-1",
		ClientKind: "tui", ClientLabel: "laptop"}); err != nil {
		t.Fatalf("Takeover: %v", err)
	}

	_, err = r.Dispatch(context.Background(), "conv-1", "keep going")
	if !errors.Is(err, orchestrator.ErrHumanTakeover) {
		t.Fatalf("Dispatch err = %v, want it to wrap orchestrator.ErrHumanTakeover", err)
	}
	if got := router.ClassifyError(err); got != registry.ErrorClassHeld {
		t.Fatalf("ClassifyError = %q, want held", got)
	}
	if msg := err.Error(); !strings.Contains(msg, "laptop") || !strings.Contains(msg, "terminal") {
		t.Fatalf("error = %q, want it to name the holder (the terminal on laptop)", msg)
	}
}
