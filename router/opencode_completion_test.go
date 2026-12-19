package router_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Loomux/server/agents"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

// openCodeScreen is a pane captured from a real opencode 2.5.1 TUI
// (agents/testdata).
func openCodeScreen(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "agents", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// openCodeHarness is the attention harness with the opencode adapter's
// completion config, prompt reader and option keys in the agent type the
// harness dispatches to (its routing stub always picks "claude-code").
// The probe, version and sign-in checks are left out: the fake target
// has no CLI. Bounds are short so a wedged turn ends fast.
func openCodeHarness(t *testing.T, screen string) (registry.Store, *fakeExecutor, *router.Router, *registry.Workspace) {
	t.Helper()
	return attentionHarnessWith(t, func(e *fakeExecutor, reg router.AgentTypeRegistry) {
		at := agents.OpenCode()
		at.Binary, at.VersionCheck, at.AuthCheck, at.SignIn, at.Install = "", nil, nil, nil, nil
		at.MaxTurnDuration = time.Minute
		at.NoProgressTimeout = 300 * time.Millisecond
		reg["claude-code"] = at
		e.capture = screen
	})
}

// LOOM-301: a turn ends when the plugin's marker appears (here, at once).
func TestOpenCode_Done(t *testing.T) {
	store, exec, r, ws := openCodeHarness(t, "")
	exec.set(func() { exec.capture, exec.fileExists = openCodeScreen(t, "opencode-idle.txt"), true })
	reply, err := r.Dispatch(context.Background(), "conv-1", "pick a colour")
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !strings.HasPrefix(reply, "relayed: ") {
		t.Errorf("reply = %q, want the finished turn relayed", reply)
	}
	if task := onlyTask(t, store, ws.ID); task.Status != registry.TaskStatusAwaitingInput {
		t.Errorf("task status = %s, want awaiting-input", task.Status)
	}
}

// LOOM-301: opencode stopped at a permission request is reported as
// needs-attention, and "deny" moves its row's cursor to Reject.
func TestOpenCode_BlockedOnPermission(t *testing.T) {
	store, exec, r, ws := openCodeHarness(t, openCodeScreen(t, "opencode-permission.txt"))
	reply, err := r.Dispatch(context.Background(), "conv-1", "run echo")
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	task := onlyTask(t, store, ws.ID)
	if task.Status != registry.TaskStatusNeedsAttention || task.Attention == nil {
		t.Fatalf("task = %s / %+v, want needs-attention", task.Status, task.Attention)
	}
	a := task.Attention
	if a.Kind != registry.AttentionPermission || a.Detail != "$ echo hi-from-test" || len(a.Options) != 3 || a.Options[2].Label != "Reject" {
		t.Errorf("attention = %+v", a)
	}
	for _, want := range []string{"echo hi-from-test", "Allow once", "Reject"} {
		if !strings.Contains(reply, want) {
			t.Errorf("reply missing %q:\n%s", want, reply)
		}
	}

	// Rejecting interrupts opencode's turn, which its plugin reports.
	exec.set(func() { exec.capture, exec.fileExists = openCodeScreen(t, "opencode-idle.txt"), true })
	if _, err := r.Dispatch(context.Background(), "conv-1", "deny"); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if keys := exec.sessionFor(task.TmuxSession).namedKeys; !slices.Equal(keys, []string{"Right", "Right", "Enter"}) {
		t.Errorf("keys = %v, want the cursor moved right to Reject", keys)
	}
}

// LOOM-301: opencode's question tool is reported as a question, and an
// answer in words goes into its "Type your own answer" option.
func TestOpenCode_BlockedOnQuestion(t *testing.T) {
	store, exec, r, ws := openCodeHarness(t, openCodeScreen(t, "opencode-question.txt"))
	if _, err := r.Dispatch(context.Background(), "conv-1", "ask me"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	task := onlyTask(t, store, ws.ID)
	if task.Status != registry.TaskStatusNeedsAttention || task.Attention == nil || task.Attention.Kind != registry.AttentionQuestion {
		t.Fatalf("task = %s / %+v, want needs-attention on a question", task.Status, task.Attention)
	}
	exec.set(func() { exec.capture, exec.fileExists = openCodeScreen(t, "opencode-idle.txt"), true })
	if _, err := r.Dispatch(context.Background(), "conv-1", "green please"); err != nil {
		t.Fatalf("answer: %v", err)
	}
	s := exec.sessionFor(task.TmuxSession)
	if !slices.Equal(s.namedKeys, []string{"Down", "Down", "Enter"}) || !slices.Contains(s.keys, "green please") {
		t.Errorf("named keys %v, typed %q; want the own-answer option, the words, Enter", s.namedKeys, s.keys)
	}
}

// LOOM-301: an opencode whose plugin never writes the marker (it didn't
// load, say) and whose pane doesn't change doesn't wedge the dispatch:
// the no-progress bound fails the turn, pane left to attach to.
func TestOpenCode_NoMarkerTimesOut(t *testing.T) {
	store, exec, r, ws := openCodeHarness(t, openCodeScreen(t, "opencode-idle.txt"))
	start := time.Now()
	_, err := r.Dispatch(context.Background(), "conv-1", "do something")
	var timeout *orchestrator.TurnTimeoutError
	if !errors.As(err, &timeout) {
		t.Fatalf("Dispatch err = %v, want a TurnTimeoutError", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("Dispatch took %s, want it bounded by the no-progress timeout", time.Since(start))
	}
	task := onlyTask(t, store, ws.ID)
	assertFailed(t, task, registry.ErrorClassTimeout, "")
	if alive, _ := exec.HasSession(context.Background(), task.TmuxSession); !alive {
		t.Error("the timed-out pane was torn down; it must be left to attach to")
	}
	// The agent is interrupted, with opencode's two Escapes.
	if keys := exec.sessionFor(task.TmuxSession).namedKeys; !slices.Equal(keys, []string{"Escape", "Escape"}) {
		t.Errorf("keys = %v, want opencode interrupted with Escape, Escape", keys)
	}
}
