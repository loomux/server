package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/dispatch"
	"github.com/Loomux/server/internal/tmuxtest"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/registry/sqlite"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/llmrouter"
	"github.com/Loomux/server/targets"
)

// TestBuild_IdleReaper_TearsDownRealSessionAutomatically proves LOOM-16
// end-to-end through the real composition: app.Build (via build, with a
// custom fast agent type) starts a real background reaper goroutine, and
// — with no further Dispatch calls at all — it discovers a real, idle
// tmux session on its own and tears it down, exactly the "verify this is
// actually exercised, don't assume it already works" the ticket asked
// for. A follow-up Dispatch for the same conversation afterward proves
// the router-level stale-session fallback (also LOOM-16) picks it back
// up with a fresh session, cooperating with the real reaper rather than
// just the simulated-kill router test.
func TestBuild_IdleReaper_TearsDownRealSessionAutomatically(t *testing.T) {
	ctx := context.Background()
	targetID := uuid.NewString()
	workspaceID := uuid.NewString()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ToolChoice struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_choice"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)

		var toolName, argsJSON string
		switch req.ToolChoice.Function.Name {
		case "route_decision":
			toolName = "route_decision"
			argsJSON = `{"action":"use_workspace","workspace_id":"` + workspaceID + `","agent_type":"echo-agent"}`
		case "condense_output":
			toolName = "condense_output"
			argsJSON = `{"reply":"still working on it","done":false}`
		}

		resp := map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "created": 1, "model": "test-model",
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id": "call_1", "type": "function",
						"function": map[string]any{"name": toolName, "arguments": argsJSON},
					}},
				},
			}},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	dbPath := filepath.Join(t.TempDir(), "test.db")
	seedStore, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open (seed): %v", err)
	}
	if err := seedStore.CreateTarget(ctx, &registry.Target{ID: targetID, Name: "t", Kind: registry.TargetKindLocal}); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}
	if err := seedStore.CreateWorkspace(ctx, &registry.Workspace{
		ID: workspaceID, Name: "ws", Path: t.TempDir(), TargetID: targetID, Status: registry.WorkspaceStatusIdle,
	}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if err := seedStore.Close(); err != nil {
		t.Fatalf("Close (seed): %v", err)
	}

	// The reaper judges idleness by a clock the test moves: it sees the
	// task idle only once the test has checked the session is there.
	// With a wall-clock threshold, everything Dispatch does after the
	// turn ends counted as idle time, and on a loaded CI runner the
	// reaper tore the session down before the check (LOOM-195).
	var ahead atomic.Int64
	socket := tmuxtest.Socket(t)
	cfg := Config{
		DBPath:     dbPath,
		TmuxSocket: socket,
		MasterKey:  []byte("01234567890123456789012345678901"[:32]),
		Router: llmrouter.Config{
			Primary: llmrouter.Tier{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model"},
		},
		ReapIdleThreshold: time.Hour,
		ReapInterval:      30 * time.Millisecond,
		reaperClock:       func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) },
	}
	agentTypes := router.AgentTypeRegistry{
		"echo-agent": router.AgentType{
			AgentConfig:    completion.AgentConfig{Tier: completion.TierIdle, IdleTimeout: 100 * time.Millisecond},
			LaunchTemplate: `sh -c 'echo reap-test-output; sleep 30'`,
		},
	}

	a, err := build(cfg, agentTypes)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	// A cleanup rather than a defer: defers run before cleanups, and the
	// session-killing cleanup below needs the store still open.
	t.Cleanup(func() { _ = a.Close() })

	reply, err := a.Dispatch(ctx, "conv-1", "start the thing", "")
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if reply != "still working on it" {
		t.Fatalf("reply = %q, want %q", reply, "still working on it")
	}

	tasks, err := a.store.ListTasksByWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("ListTasksByWorkspace = %+v, want exactly 1 task", tasks)
	}
	task := tasks[0]

	realExec := targets.NewLocalExecutor(socket)
	t.Cleanup(func() {
		if err := realExec.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	// Kill every session this workspace's tasks launched, whichever way
	// the test exits. Agents sleep 30s and a pane outlives its process
	// (remain-on-exit, LOOM-71), so a session left behind by a failed
	// assertion would otherwise linger in the user's tmux server.
	// Cleanups run LIFO, so this runs before a.Close and the store is
	// still open.
	t.Cleanup(func() {
		all, err := a.store.ListTasksByWorkspace(context.Background(), workspaceID)
		if err != nil {
			t.Errorf("ListTasksByWorkspace (cleanup): %v", err)
			return
		}
		for _, tk := range all {
			_ = realExec.KillSession(context.Background(), tk.TmuxSession)
		}
	})
	exists, err := realExec.HasSession(ctx, task.TmuxSession)
	if err != nil {
		t.Fatalf("HasSession (before reap): %v", err)
	}
	if !exists {
		t.Fatal("real tmux session already gone right after Dispatch — test setup is wrong")
	}

	// No further Dispatch calls from here — only the real background
	// reaper goroutine (started inside build/Build) should tear this
	// down, entirely on its own, now that its clock is past the
	// threshold.
	ahead.Store(int64(2 * time.Hour))
	deadline := time.After(15 * time.Second)
	for {
		exists, err := realExec.HasSession(ctx, task.TmuxSession)
		if err != nil {
			t.Fatalf("HasSession (polling): %v", err)
		}
		if !exists {
			break
		}
		select {
		case <-deadline:
			t.Fatal("real reaper never tore down the idle session within the deadline")
		case <-time.After(30 * time.Millisecond):
		}
	}

	// Reap kills the session before it records ReapedAt, so the session
	// vanishing doesn't mean the write has landed yet (LOOM-34): poll for
	// it rather than reading once.
	var reaped *registry.Task
	reapedDeadline := time.After(5 * time.Second)
	for {
		reaped, err = a.store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatalf("GetTask (after reap): %v", err)
		}
		if reaped.ReapedAt != nil {
			break
		}
		select {
		case <-reapedDeadline:
			t.Fatal("ReapedAt still nil 5s after the session was torn down")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Back to real time, so the reaper leaves the follow-up's fresh
	// session alone.
	ahead.Store(0)
	if reaped.Status != registry.TaskStatusAwaitingInput {
		t.Fatalf("task Status after reap = %q, want unchanged %q", reaped.Status, registry.TaskStatusAwaitingInput)
	}

	// Follow-up for the same conversation: the router-level stale-session
	// fallback (also LOOM-16) should transparently launch a fresh real
	// session rather than erroring out.
	// Sent as a client sends it, so the reply is on record as a dispatch.
	d, err := a.Dispatches().Submit(ctx, dispatch.Request{ConversationID: "conv-1", Message: "keep going"})
	if err != nil {
		t.Fatalf("Submit (after reap): %v", err)
	}
	if d, err = a.Dispatches().Wait(ctx, d.ID); err != nil {
		t.Fatalf("Wait (after reap): %v", err)
	}
	if d.Status != registry.DispatchStatusSucceeded || d.Reply != "still working on it" {
		t.Fatalf("dispatch (after reap) = %s, reply %q, error %q, want %q", d.Status, d.Reply, d.Error, "still working on it")
	}

	tasksAfter, err := a.store.ListTasksByWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("ListTasksByWorkspace (after fallback): %v", err)
	}
	// The fresh session is still open (done: false); the cleanup above
	// kills it.
	if len(tasksAfter) != 2 {
		t.Fatalf("ListTasksByWorkspace = %+v, want 2 tasks (the reaped one, now Failed, plus a fresh one)", tasksAfter)
	}

	// The first agent waited until that reply, and the reply is what ended
	// the wait, though its session was long gone (LOOM-322).
	waits, _, err := a.store.ListWaits(ctx, reaped.UpdatedAt.Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("ListWaits: %v", err)
	}
	if len(waits) != 1 || waits[0].TaskID != task.ID || !waits[0].OpenedAt.Equal(reaped.UpdatedAt) ||
		waits[0].CloseReason != registry.WaitAnswered {
		t.Fatalf("ended waits = %+v, want the reaped task's, opened %v and answered", waits, reaped.UpdatedAt)
	}
}
