package router_test

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/credentials"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/routertest"
)

// oneShotAgent runs headless the way the real adapters do, and takes a
// persona and a pin.
func oneShotAgent() router.AgentType {
	at := personaAgent()
	at.OneShot = &router.OneShotArgs{
		Args:            []string{"-p"},
		PermissionArgs:  []string{"--mode", "auto"},
		PermissionModes: map[string][]string{registry.PermissionModeManual: {"--mode", "manual"}},
	}
	return at
}

// oneShotTarget plays the target side of a one-shot: it records the start
// script, answers the exit-status poll once the run has "finished"
// (after polls polls), and serves the run's stdout and stderr.
type oneShotTarget struct {
	mu       sync.Mutex
	started  string
	polls    int
	finishAt int // polls before rc appears; <0: never
	rc       string
	stdout   string
	stderr   string
	killed   bool
	startErr error
	removed  bool
	commands []string
	onStart  func() // run when the run starts, under mu
}

func (o *oneShotTarget) runOnce(command string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.commands = append(o.commands, command)
	switch {
	case strings.Contains(command, `mkdir -p "$LOOMUX_ONESHOT_DIR"`):
		o.started = command
		if o.onStart != nil {
			o.onStart()
		}
		return "", o.startErr
	case strings.HasPrefix(command, "cat ") && strings.Contains(command, "/rc'"):
		o.polls++
		if o.finishAt >= 0 && o.polls > o.finishAt {
			return o.rc + "\n", nil
		}
		return "", nil
	case strings.HasPrefix(command, "head -c "):
		if n := byteCount(command); n < len(o.stdout) {
			return o.stdout[:n], nil
		}
		return o.stdout, nil
	case strings.HasPrefix(command, "tail -c "):
		if n := byteCount(command); n < len(o.stderr) {
			return o.stderr[len(o.stderr)-n:], nil
		}
		return o.stderr, nil
	case strings.Contains(command, "kill -TERM"):
		o.killed = true
		return "", nil
	case strings.HasPrefix(command, "rm -rf ") || strings.Contains(command, "rm -f prompt"):
		o.removed = true
		return "", nil
	}
	return "", nil
}

func oneShotRouter(t *testing.T, at router.AgentType, target *oneShotTarget, opts ...router.Option) (registry.Store, *registry.Workspace, *fakeExecutor, *router.Router) {
	t.Helper()
	return oneShotRouterRouted(t, at, target, func(ws *registry.Workspace) router.Decision {
		return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}
	}, opts...)
}

// oneShotRouterRouted is oneShotRouter with the routing model's decision
// given.
func oneShotRouterRouted(t *testing.T, at router.AgentType, target *oneShotTarget, route func(*registry.Workspace) router.Decision,
	opts ...router.Option) (registry.Store, *registry.Workspace, *fakeExecutor, *router.Router) {
	t.Helper()
	return oneShotRouterAgents(t, map[string]router.AgentType{"claude-code": at}, target, route, opts...)
}

// oneShotRouterAgents is oneShotRouterRouted with every agent type given.
func oneShotRouterAgents(t *testing.T, agents map[string]router.AgentType, target *oneShotTarget, route func(*registry.Workspace) router.Decision,
	opts ...router.Option) (registry.Store, *registry.Workspace, *fakeExecutor, *router.Router) {
	t.Helper()
	store := newTestStore(t)
	ws := createFixtureWorkspace(t, store)
	exec := newFakeExecutor()
	exec.runOnce = target.runOnce
	cfg := completion.AgentConfig{Tier: completion.TierIdle, IdleTimeout: 20 * time.Millisecond}
	agentTypes := router.AgentTypeRegistry{"": router.AgentType{AgentConfig: cfg}}
	for name, at := range agents {
		at.AgentConfig = cfg
		agentTypes[name] = at
	}
	markerDir := t.TempDir()
	detector := completion.NewDetector(store, exec.factory(), agentTypes.CompletionConfig(), markerDir)
	orch := orchestrator.New(store, exec.factory(), detector)
	model := &routertest.StubRoutingModel{
		DecideFunc: func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
			return route(ws), nil
		},
		RelayFunc: func(ctx context.Context, captured string) (router.RelayResult, error) {
			return router.RelayResult{Reply: "working", Done: false}, nil
		},
	}
	opts = append([]router.Option{router.WithOneShotPoll(time.Millisecond)}, opts...)
	r := router.New(store, orch, exec.factory(), credentials.NewResolver(store), agentTypes, model, markerDir, opts...)
	return store, ws, exec, r
}

func oneShotTasks(t *testing.T, store registry.Store, workspaceID string) []*registry.Task {
	t.Helper()
	tasks, err := store.ListTasksByWorkspace(context.Background(), workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	var out []*registry.Task
	for _, tk := range tasks {
		if tk.Kind == registry.TaskKindOneShot {
			out = append(out, tk)
		}
	}
	return out
}

// LOOM-351: a one-shot runs the headless form detached on the target, in
// the workspace, stdin closed, no pane; its stdout is the reply and is
// kept on the task, which ends completed with its exit code.
func TestDispatch_OneShot(t *testing.T) {
	target := &oneShotTarget{finishAt: 2, rc: "0", stdout: "LGTM: no findings\n"}
	store, ws, exec, r := oneShotRouter(t, oneShotAgent(), target)

	reply, err := r.Dispatch(context.Background(), "conv-1", "-- --model fable review the diff", router.WithOneShot())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if reply != "LGTM: no findings\n" {
		t.Errorf("reply = %q, want the stdout as it is", reply)
	}
	if len(exec.sessions) != 0 {
		t.Errorf("tmux sessions = %d, want none: a one-shot has no pane", len(exec.sessions))
	}
	start := target.started
	for _, want := range []string{
		`agent '-p' '--mode' 'auto' <"$LOOMUX_ONESHOT_DIR/prompt" >"$LOOMUX_ONESHOT_DIR/out" 2>"$LOOMUX_ONESHOT_DIR/err" &`,
		"\n-- --model fable review the diff\nLOOMUX_PROMPT_",
		"cd '" + ws.Path + "'",
		`timeout -k 30`,
		"LOOMUX_TASK_ID=",
	} {
		if !strings.Contains(start, want) {
			t.Errorf("start script lacks %q:\n%s", want, start)
		}
	}
	tasks := oneShotTasks(t, store, ws.ID)
	if len(tasks) != 1 {
		t.Fatalf("one-shot tasks = %+v, want one", tasks)
	}
	task := tasks[0]
	if task.Status != registry.TaskStatusCompleted || task.TmuxSession != "" || task.Output != "LGTM: no findings\n" ||
		task.ExitCode == nil || *task.ExitCode != 0 || task.AgentType != "claude-code" {
		t.Errorf("task = %+v, want completed, no session, output kept, exit 0", task)
	}
	if !target.removed {
		t.Error("the run's files on the target weren't removed")
	}
	msgs, _ := store.ListMessagesByConversation(context.Background(), "conv-1")
	if len(msgs) == 0 || msgs[len(msgs)-1].Content != reply || msgs[len(msgs)-1].TaskID != task.ID {
		t.Errorf("messages = %+v, want the reply logged against the task", msgs)
	}
	if ws2, _ := store.GetWorkspace(context.Background(), ws.ID); ws2.Status != registry.WorkspaceStatusIdle {
		t.Errorf("workspace status = %q after the run, want idle", ws2.Status)
	}
}

// A persona and a pin go on the headless command as on a pane's, and the
// target's permission mode maps to the headless form's own flags.
func TestDispatch_OneShotPersonaPinAndMode(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "ok"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
	pinTarget(t, store, ws.TargetID, map[string]registry.AgentArgs{"claude-code": {Model: "opus"}})
	tg, _ := store.GetTarget(context.Background(), ws.TargetID)
	tg.PermissionMode = registry.PermissionModeManual
	if err := store.UpdateTarget(context.Background(), tg); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot(), router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if want := `agent '-p' '--mode' 'manual' '--agent' 'reviewer' '--model' 'opus' <"$LOOMUX_ONESHOT_DIR/prompt"`; !strings.Contains(target.started, want) {
		t.Errorf("start script lacks %q:\n%s", want, target.started)
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	if task.Persona != "reviewer" || task.AgentArgs.Model != "opus" {
		t.Errorf("task = persona %q, agent_args %+v", task.Persona, task.AgentArgs)
	}
}

// A run that exits non-zero fails its task with the end of its stderr and
// keeps its stdout; the dispatch fails as agent_exited.
func TestDispatch_OneShotExitNonZero(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "2", stdout: "partial", stderr: "warming up\nError: not signed in"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err == nil || router.ClassifyError(err) != registry.ErrorClassAgentExited ||
		!strings.Contains(err.Error(), "exited with status 2: Error: not signed in") {
		t.Fatalf("Dispatch = %v (class %q), want agent_exited naming the status and stderr's last line", err, router.ClassifyError(err))
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	if task.Status != registry.TaskStatusFailed || task.ErrorClass != registry.ErrorClassAgentExited ||
		task.OutputTail != "warming up\nError: not signed in" || task.Output != "partial" || *task.ExitCode != 2 {
		t.Errorf("task = %+v", task)
	}
}

// Past its time limit a run is stopped on the target and its task failed
// as timeout.
func TestDispatch_OneShotTimeout(t *testing.T) {
	target := &oneShotTarget{finishAt: -1}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target, router.WithOneShotTimeout(50*time.Millisecond))
	_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err == nil || router.ClassifyError(err) != registry.ErrorClassTimeout {
		t.Fatalf("Dispatch = %v, want a timeout", err)
	}
	if !target.killed || !target.removed {
		t.Errorf("killed %v, removed %v; want the run stopped and its files removed", target.killed, target.removed)
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	if task.Status != registry.TaskStatusFailed || task.ErrorClass != registry.ErrorClassTimeout {
		t.Errorf("task = %s %s, want failed timeout", task.Status, task.ErrorClass)
	}
}

// A one-shot never touches the conversation's open agent: no keys reach
// its pane, it stays open, and a later message still goes to it.
func TestDispatch_OneShotBesideAnOpenTask(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "review done"}
	store, ws, exec, r := oneShotRouter(t, oneShotAgent(), target)
	ctx := context.Background()
	if _, err := r.Dispatch(ctx, "conv-1", "build the feature"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	sess := onlySession(t, exec)
	keys := len(sess.keys)
	open := onlyTask(t, store, ws.ID)

	if _, err := r.Dispatch(ctx, "conv-1", "review it", router.WithOneShot()); err != nil {
		t.Fatalf("Dispatch(one-shot): %v", err)
	}
	if len(sess.keys) != keys {
		t.Errorf("keys reached the open pane: %q", sess.keys[keys:])
	}
	if got, _ := store.GetTask(ctx, open.ID); got.Status != registry.TaskStatusAwaitingInput {
		t.Errorf("open task = %s, want it left awaiting input", got.Status)
	}
	if _, err := r.Dispatch(ctx, "conv-1", "now add tests"); err != nil {
		t.Fatalf("Dispatch(follow-up): %v", err)
	}
	if len(exec.sessions) != 1 || len(sess.keys) == keys {
		t.Errorf("sessions %d, keys %d→%d: the follow-up should go to the open pane", len(exec.sessions), keys, len(sess.keys))
	}
}

// An agent type with no headless form runs nothing.
func TestDispatch_OneShotUnsupported(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "0"}
	store, ws, exec, r := oneShotRouter(t, personaAgent(), target)
	_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err == nil || !strings.Contains(err.Error(), "can't run headless") {
		t.Fatalf("Dispatch = %v, want a refusal", err)
	}
	if target.started != "" || len(exec.sessions) != 0 || len(oneShotTasks(t, store, ws.ID)) != 0 {
		t.Errorf("something ran: started %q, sessions %d", target.started, len(exec.sessions))
	}
}

// Output past the bound is cut, with a note.
func TestDispatch_OneShotOutputBounded(t *testing.T) {
	big := strings.Repeat("x", registry.MaxOneShotOutput+10)
	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: big}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	reply, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if !strings.HasSuffix(reply, "[output cut at 128 KiB]") || len(reply) > registry.MaxOneShotOutput+64 {
		t.Errorf("reply is %d bytes ending %q", len(reply), reply[len(reply)-40:])
	}
	if task := oneShotTasks(t, store, ws.ID)[0]; task.Output != reply {
		t.Error("task output differs from the reply")
	}
}

// A run cancelled with its dispatch is stopped and fails as cancelled.
func TestDispatch_OneShotCancelled(t *testing.T) {
	target := &oneShotTarget{finishAt: -1}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Dispatch(ctx, "conv-1", "review", router.WithOneShot())
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		target.mu.Lock()
		polled := target.polls > 0
		target.mu.Unlock()
		if polled {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel(orchestrator.ErrCancelled)
	if err := <-done; err == nil || !errors.Is(err, orchestrator.ErrCancelled) {
		t.Fatalf("Dispatch = %v, want cancelled", err)
	}
	target.mu.Lock()
	killed := target.killed
	target.mu.Unlock()
	if !killed {
		t.Error("the run wasn't stopped")
	}
	if task := oneShotTasks(t, store, ws.ID)[0]; task.Status != registry.TaskStatusFailed || task.ErrorClass != registry.ErrorClassCancelled {
		t.Errorf("task = %s %s, want failed cancelled", task.Status, task.ErrorClass)
	}
}

// A one-shot a previous loomuxd left running is failed at startup without
// asking the target for a session it never had, and is never resumed.
func TestReconcileTasks_OneShot(t *testing.T) {
	store, exec, r, ws := reconcileHarness(t)
	ctx := context.Background()
	now := time.Now().UTC()
	task := &registry.Task{ID: "one-shot-1", WorkspaceID: ws.ID, Kind: registry.TaskKindOneShot, AgentType: "claude-code",
		Status: registry.TaskStatusRunning, ConversationID: "conv-1", CreatedAt: now, UpdatedAt: now}
	if err := store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, run := r.ResumeDispatch(ctx, &registry.Dispatch{ID: "d1", ConversationID: "conv-1"}); run != nil {
		t.Error("ResumeDispatch would resume a one-shot")
	}
	var asked []string
	exec.set(func() {
		exec.runOnce = func(command string) (string, error) { asked = append(asked, command); return "", nil }
	})
	r.ReconcileTasks(ctx, leftRunning(t, r), nil)
	assertFailed(t, mustTask(t, store, task.ID), registry.ErrorClassSessionLost, "output was not collected")
	// Its process is stopped and its files removed (review of #608), and
	// no tmux session is asked about.
	all := strings.Join(asked, "\n")
	if !strings.Contains(all, "kill -TERM") || !strings.Contains(all, "rm -f prompt") || !strings.Contains(all, "oneshot-one-shot-1'/abandoned") ||
		len(exec.sessions) != 0 {
		t.Errorf("target asked %q, sessions %d; want the run stopped and removed", asked, len(exec.sessions))
	}
}

// A one-shot routed to a shell command runs nothing.
func TestDispatch_OneShotRoutedToACommand(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "0"}
	store, ws, exec, r := oneShotRouterRouted(t, oneShotAgent(), target, func(ws *registry.Workspace) router.Decision {
		return router.Decision{Action: router.ActionRunCommand, TargetID: ws.TargetID, Command: "uptime"}
	})
	_, err := r.Dispatch(context.Background(), "conv-1", "uptime", router.WithOneShot())
	if err == nil || !strings.Contains(err.Error(), "nothing was run") {
		t.Fatalf("Dispatch = %v, want a refusal", err)
	}
	if target.started != "" || len(exec.sessions) != 0 {
		t.Errorf("something ran")
	}
	tasks, _ := store.ListTasksByWorkspace(context.Background(), ws.ID)
	if len(tasks) != 0 {
		t.Errorf("tasks = %+v, want none", tasks)
	}
}

// An offer made for a one-shot runs a one-shot on its "yes"; a one-shot
// "yes" to an offer made for a pane runs nothing.
func TestDispatch_OneShotCarriedThroughAnOffer(t *testing.T) {
	withOneShot := func(reg router.AgentTypeRegistry) {
		at := reg["codex"]
		at.OneShot = &router.OneShotArgs{Args: []string{"exec"}}
		reg["codex"] = at
	}
	ctx := context.Background()

	t.Run("yes", func(t *testing.T) {
		h := newAvailabilityHarnessWith(t, withOneShot)
		h.probes.install("codex")
		h.setPolicy(t, registry.TargetPolicy{RequireConfirmation: true})
		target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "reviewed"}
		h.exec.set(func() {
			h.exec.runOnce = func(command string) (string, error) {
				if strings.Contains(command, "oneshot-") {
					return target.runOnce(command)
				}
				return h.probes.runOnce(command)
			}
		})
		h.decide(h.provisionDecision("codex"))
		if _, err := h.r.Dispatch(ctx, "conv-1", "set up a workspace and review", router.WithOneShot()); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		h.noSideEffects(t)
		reply, err := h.r.Dispatch(ctx, "conv-1", "yes")
		if err != nil {
			t.Fatalf("Dispatch(yes): %v", err)
		}
		if reply != "reviewed" || !strings.Contains(target.started, `'exec'`) {
			t.Errorf("reply %q, started %q; want the one-shot run", reply, target.started)
		}
		for _, c := range h.exec.launchedCommands() {
			if strings.Contains(c, "codex") {
				t.Errorf("an agent pane was launched: %q", c)
			}
		}
	})
	t.Run("one-shot yes to a pane's offer", func(t *testing.T) {
		h := newAvailabilityHarnessWith(t, withOneShot)
		h.probes.install("codex")
		h.setPolicy(t, registry.TargetPolicy{RequireConfirmation: true})
		h.decide(h.provisionDecision("codex"))
		if _, err := h.r.Dispatch(ctx, "conv-1", "set up a workspace"); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		_, err := h.r.Dispatch(ctx, "conv-1", "yes", router.WithOneShot())
		if err == nil || !strings.Contains(err.Error(), "can't answer an offer made for an agent in a pane") {
			t.Fatalf("Dispatch(yes) = %v, want a refusal", err)
		}
		h.noSideEffects(t)
		if ws := h.workspaces(t); len(ws) != 0 {
			t.Errorf("workspaces = %+v, want none", ws)
		}
	})
}

// Output is redacted before it is cut: a vault secret the 128 KiB cut, or
// the stderr tail's start, would split leaves no fragment (review of #608).
func TestDispatch_OneShotRedactsBeforeCutting(t *testing.T) {
	const secret = "sk-ONESHOT-boundary-secret-0123456789"
	target := &oneShotTarget{finishAt: 0, rc: "0",
		stdout: strings.Repeat("x", registry.MaxOneShotOutput-10) + secret + " after"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	if err := store.CreateCredential(context.Background(), &registry.Credential{
		ID: uuid.NewString(), Name: "MY_TOKEN", Value: secret,
	}); err != nil {
		t.Fatal(err)
	}
	reply, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if strings.Contains(reply, secret[:10]) || !strings.HasSuffix(reply, "[output cut at 128 KiB]") {
		t.Errorf("reply ends %q: a fragment of the secret survived, or no cut note", reply[len(reply)-80:])
	}

	target.rc, target.stdout = "1", "partial"
	target.stderr = secret + strings.Repeat("y", 4090)
	if _, err := r.Dispatch(context.Background(), "conv-2", "review", router.WithOneShot()); err == nil {
		t.Fatal("Dispatch succeeded, want agent_exited")
	}
	for _, task := range oneShotTasks(t, store, ws.ID) {
		if task.Status == registry.TaskStatusFailed && strings.Contains(task.OutputTail, secret[len(secret)-6:]) {
			t.Errorf("stderr tail keeps the secret's end: %q", task.OutputTail[:40])
		}
	}
}

func byteCount(command string) int {
	f := strings.Fields(command)
	n, _ := strconv.Atoi(f[2])
	return n
}

// A start call that fails may have started the run anyway (a cancel, a
// dropped connection): it is stopped and its files removed (review of
// #608).
func TestDispatch_OneShotStartFailureStopsTheRun(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "0", startErr: errors.New("connection reset")}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot()); err == nil ||
		!strings.Contains(err.Error(), "could not start the one-shot") {
		t.Fatalf("Dispatch = %v, want a start failure", err)
	}
	if !target.killed || !target.removed {
		t.Errorf("killed %v, removed %v; want the run stopped and removed", target.killed, target.removed)
	}
	if task := oneShotTasks(t, store, ws.ID)[0]; task.Status != registry.TaskStatusFailed {
		t.Errorf("task = %s, want failed", task.Status)
	}
}

// Redaction can shrink a read that stopped short of the end below the
// bound: the reply still says it was cut (review of #608).
func TestDispatch_OneShotCutNoteSurvivesRedaction(t *testing.T) {
	const secret = "sk-ONESHOT-repeated-secret-0123456789"
	stdout := strings.Repeat(secret+" ", (registry.MaxOneShotOutput+(64<<10))/len(secret)+10)
	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: stdout}
	store, _, _, r := oneShotRouter(t, oneShotAgent(), target)
	if err := store.CreateCredential(context.Background(), &registry.Credential{
		ID: uuid.NewString(), Name: "MY_TOKEN", Value: secret,
	}); err != nil {
		t.Fatal(err)
	}
	reply, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(reply) >= registry.MaxOneShotOutput || !strings.HasSuffix(reply, "[output cut at 128 KiB]") || strings.Contains(reply, secret) {
		t.Errorf("reply is %d bytes ending %q; want it short of the bound, redacted and marked cut", len(reply), reply[len(reply)-40:])
	}
}

// A one-shot beside an open task runs the agent type the routing model
// chose for it, not the open task's (review of #608): affinity keeps a
// follow-up in the open pane's agent, but a one-shot never goes into that
// pane. Its choice is checked against what the target has installed, as
// any fresh launch's is.
func TestDispatch_OneShotKeepsItsAgentTypeBesideAnOpenTask(t *testing.T) {
	codex := oneShotAgent()
	codex.LaunchTemplate = "codex"
	codex.OneShot.Args = []string{"exec"}
	agent := "claude-code"
	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "ok"}
	store, ws, exec, r := oneShotRouterAgents(t, map[string]router.AgentType{"claude-code": oneShotAgent(), "codex": codex}, target,
		func(ws *registry.Workspace) router.Decision {
			return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: agent}
		})
	ctx := context.Background()
	if _, err := r.Dispatch(ctx, "conv-1", "build it"); err != nil {
		t.Fatalf("Dispatch (pane): %v", err)
	}
	if len(exec.sessions) != 1 {
		t.Fatalf("sessions = %d, want the open claude-code pane", len(exec.sessions))
	}

	agent = "codex"
	if _, err := r.Dispatch(ctx, "conv-1", "have codex review it", router.WithOneShot()); err != nil {
		t.Fatalf("Dispatch (one-shot): %v", err)
	}
	if !strings.Contains(target.started, `codex 'exec' '--mode' 'auto' <"$LOOMUX_ONESHOT_DIR/prompt"`) {
		t.Errorf("start script runs the wrong agent:\n%s", target.started)
	}
	tasks := oneShotTasks(t, store, ws.ID)
	if len(tasks) != 1 || tasks[0].AgentType != "codex" {
		t.Fatalf("one-shot tasks = %+v, want one codex task", tasks)
	}

	// The choice is checked like a fresh launch's: codex recorded as not
	// installed on the target is swapped for one that is, and the reply
	// says so.
	if err := store.SetTargetAgent(ctx, &registry.TargetAgent{TargetID: ws.TargetID, AgentType: "codex", Available: false}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTargetAgent(ctx, &registry.TargetAgent{TargetID: ws.TargetID, AgentType: "claude-code", Available: true}); err != nil {
		t.Fatal(err)
	}
	reply, err := r.Dispatch(ctx, "conv-1", "review it again", router.WithOneShot())
	if err != nil {
		t.Fatalf("Dispatch (one-shot, codex missing): %v", err)
	}
	if !strings.HasPrefix(reply, "Using claude-code: codex isn't installed") {
		t.Errorf("reply = %q, want the substitution note", reply)
	}
	if tasks := oneShotTasks(t, store, ws.ID); len(tasks) != 2 || tasks[1].AgentType != "claude-code" {
		t.Errorf("one-shot tasks = %+v, want the second one substituted to claude-code", tasks)
	}
}

// A one-shot naming no persona runs as the conversation's (LOOM-350,
// review of #607): it is a fresh agent like a relaunched pane, so the
// persona the conversation's last agent ran as carries over, and is
// checked against the allow-list again.
func TestDispatch_OneShotKeepsTheConversationsPersona(t *testing.T) {
	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "ok"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
	ctx := context.Background()
	if _, err := r.Dispatch(ctx, "conv-1", "review", router.WithOneShot(), router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	target.started = ""
	if _, err := r.Dispatch(ctx, "conv-1", "and once more", router.WithOneShot()); err != nil {
		t.Fatalf("Dispatch (follow-up): %v", err)
	}
	if !strings.Contains(target.started, `'--agent' 'reviewer'`) {
		t.Errorf("follow-up start script lacks the persona:\n%s", target.started)
	}
	if tasks := oneShotTasks(t, store, ws.ID); len(tasks) != 2 || tasks[1].Persona != "reviewer" {
		t.Errorf("one-shot tasks = %+v, want the follow-up to record reviewer", tasks)
	}

	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"builder"}})
	target.started = ""
	_, err := r.Dispatch(ctx, "conv-1", "a third time", router.WithOneShot())
	wantPersonaRefused(t, err, `persona "reviewer" is not allowed for claude-code`)
	if target.started != "" {
		t.Errorf("a run started after the refusal:\n%s", target.started)
	}
}

// A secret cut by the read itself never appears, even partly, in what is
// kept (review of #608): the last 64 KiB of a full stdout read, and the
// first 64 KiB of a full stderr read, are read only for redaction, even
// when redacting a big secret shrank the rest below the bound. A secret
// crossing the 128 KiB cut is redacted whole or left out.
func TestDispatch_OneShotSecretAtTheReadBoundary(t *testing.T) {
	const (
		atRead = "sk-READ-boundary-secret-0123456789ab" // cut by the stdout read's end
		atCut  = "pk-KEEP-boundary-secret-9876543210cd" // crossing the 128 KiB cut
		atTail = "tk-TAIL-boundary-secret-5555566666ef" // cut by the stderr read's start
	)
	big := "BIG-" + strings.Repeat("q", 1996) // redacted to one short placeholder
	m, margin, tailMax := registry.MaxOneShotOutput, 64<<10, 4<<10

	var out strings.Builder
	out.WriteString(strings.Repeat(big, 36)) // 72000 bytes: redaction shrinks the read below m
	out.WriteString(strings.Repeat("x", m-10-out.Len()))
	out.WriteString(atCut)
	out.WriteString(strings.Repeat("x", m+margin-20-out.Len()))
	out.WriteString(atRead + " and more after the read")
	if !strings.HasPrefix(out.String()[m+margin-20:], atRead[:20]) || out.String()[m+margin-20+20] != atRead[20] {
		t.Fatal("fixture: the secret doesn't cross the read's end")
	}

	// stderr: atTail begins 10 bytes before the tail read starts.
	body := strings.Repeat(big, 33) // 66000 bytes
	body += strings.Repeat("z", tailMax+margin-(len(atTail)-10)-len(body))
	stderr := strings.Repeat("y", 1000) + atTail + body
	if start := len(stderr) - (tailMax + margin); stderr[start-10:start-10+len(atTail)] != atTail {
		t.Fatal("fixture: the secret doesn't cross the stderr read's start")
	}

	target := &oneShotTarget{finishAt: 0, rc: "0", stdout: out.String()}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	for name, v := range map[string]string{"BIG": big, "AT_READ": atRead, "AT_CUT": atCut, "AT_TAIL": atTail} {
		if err := store.CreateCredential(context.Background(), &registry.Credential{ID: uuid.NewString(), Name: name, Value: v}); err != nil {
			t.Fatal(err)
		}
	}
	reply, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	for _, kept := range []string{reply, task.Output} {
		for _, frag := range []string{atRead[:8], atCut[:8], "qqqqqqqq"} {
			if strings.Contains(kept, frag) {
				t.Errorf("output keeps %q (a fragment of a secret); it ends %q", frag, kept[max(0, len(kept)-80):])
			}
		}
		if !strings.HasSuffix(kept, "[output cut at 128 KiB]") || len(kept) < 50<<10 {
			t.Errorf("output is %d bytes ending %q; want the text before the cut, marked cut", len(kept), kept[max(0, len(kept)-40):])
		}
	}

	target.rc, target.stdout, target.stderr = "1", "partial", stderr
	if _, err := r.Dispatch(context.Background(), "conv-2", "review", router.WithOneShot()); err == nil {
		t.Fatal("Dispatch succeeded, want agent_exited")
	}
	var failed *registry.Task
	for _, tk := range oneShotTasks(t, store, ws.ID) {
		if tk.Status == registry.TaskStatusFailed {
			failed = tk
		}
	}
	if failed == nil {
		t.Fatal("no failed one-shot task")
	}
	if strings.Contains(failed.OutputTail, atTail[len(atTail)-8:]) || strings.Contains(failed.OutputTail, "qqqqqqqq") {
		t.Errorf("stderr tail keeps a fragment of a secret: %q", failed.OutputTail[:min(60, len(failed.OutputTail))])
	}
	if !strings.HasPrefix(failed.OutputTail, "zzz") {
		t.Errorf("stderr tail = %q..., want the stderr's end", failed.OutputTail[:min(20, len(failed.OutputTail))])
	}
}

// An agent type with StrictModes (LOOM-301) runs a one-shot only under a
// permission mode it maps, both in its pane profile and in its headless
// form's own flags: otherwise nothing starts, rather than the headless
// form running on its default flags.
func TestDispatch_OneShotStrictModes(t *testing.T) {
	strict := oneShotAgent()
	strict.Profile.StrictModes = true
	strict.Profile.PermissionModes = map[string][]string{
		registry.PermissionModeManual:      {"--mode", "manual"},
		registry.PermissionModeAcceptEdits: {"--mode", "edits"},
	}
	for _, tc := range []struct {
		mode string
		want string // "" runs
	}{
		{registry.PermissionModeManual, ""},
		{registry.PermissionModeAuto, `permission mode not supported: "auto"`},
		{registry.PermissionModeAcceptEdits, `permission mode not supported for a one-shot: "accept-edits"`},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "ok"}
			store, ws, _, r := oneShotRouter(t, strict, target)
			tg, _ := store.GetTarget(context.Background(), ws.TargetID)
			tg.PermissionMode = tc.mode
			if err := store.UpdateTarget(context.Background(), tg); err != nil {
				t.Fatal(err)
			}
			_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
			if tc.want == "" {
				if err != nil || !strings.Contains(target.started, `'--mode' 'manual'`) {
					t.Errorf("Dispatch = %v, start script %q; want it run in manual mode", err, target.started)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, router.ErrPermissionModeUnsupported) {
				t.Errorf("Dispatch = %v, want %q", err, tc.want)
			}
			if target.started != "" {
				t.Errorf("a run started:\n%s", target.started)
			}
		})
	}
}

// A credential named like the start script's own state (LOOMUX_*, IFS),
// which the credentials API refuses but a row stored before that rule
// could still have, fails the one-shot before anything starts (review of
// #608): its env file is sourced in that script's shell.
func TestDispatch_OneShotRefusesAReservedCredentialName(t *testing.T) {
	for _, name := range []string{"LOOMUX_ONESHOT_DIR", "IFS", "PATH"} {
		t.Run(name, func(t *testing.T) {
			target := &oneShotTarget{finishAt: 0, rc: "0", stdout: "ok"}
			store, _, _, r := oneShotRouter(t, oneShotAgent(), target)
			if err := store.CreateCredential(context.Background(), &registry.Credential{
				ID: uuid.NewString(), Name: name, Value: "/tmp/elsewhere",
			}); err != nil {
				t.Fatal(err)
			}
			_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot())
			if err == nil || !strings.Contains(err.Error(), "has a name the shell or Loomux reserves") ||
				router.ClassifyError(err) != registry.ErrorClassLaunchFailed {
				t.Errorf("Dispatch = %v (class %q), want a launch failure naming the reserved credential", err, router.ClassifyError(err))
			}
			if target.started != "" {
				t.Errorf("a run started:\n%s", target.started)
			}
		})
	}
}

// A credential rotated, or deleted, while the run goes is still redacted
// from what it printed: its output is redacted against the values it was
// started with as well as the vault's (review of #608, round 2).
func TestDispatch_OneShotRedactsACredentialRotatedWhileItRan(t *testing.T) {
	const old, fresh = "old-token-value-0123456789", "new-token-value-9876543210"
	target := &oneShotTarget{finishAt: 1, rc: "1", stdout: "auth used " + old + "\n", stderr: "401 for " + old}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	for _, change := range []func(id string) error{
		func(id string) error { return store.SetCredentialValue(context.Background(), id, fresh) },
		func(id string) error { return store.DeleteCredential(context.Background(), id) },
	} {
		// Each run starts with the old value in the vault.
		creds, err := store.ListCredentials(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range creds {
			if err := store.DeleteCredential(context.Background(), c.ID); err != nil {
				t.Fatal(err)
			}
		}
		id := uuid.NewString()
		if err := store.CreateCredential(context.Background(), &registry.Credential{ID: id, Name: "MY_TOKEN", Value: old}); err != nil {
			t.Fatal(err)
		}
		target.onStart = func() {
			if err := change(id); err != nil {
				t.Error(err)
			}
		}
		conv := uuid.NewString()
		if _, err := r.Dispatch(context.Background(), conv, "review", router.WithOneShot()); err == nil {
			t.Fatal("Dispatch succeeded, want agent_exited")
		}
	}
	tasks := oneShotTasks(t, store, ws.ID)
	if len(tasks) != 2 {
		t.Fatalf("%d one-shot tasks, want 2", len(tasks))
	}
	for _, task := range tasks {
		if strings.Contains(task.Output, old[:9]) || strings.Contains(task.OutputTail, old[:9]) {
			t.Errorf("task keeps the credential's value it ran with: output %q, stderr %q", task.Output, task.OutputTail)
		}
	}
}

// A private key block the redaction can't match, because it starts before
// the stdout read's cut and ends past the read, or starts before the
// stderr read's start, leaves none of itself (review of #608, round 2):
// its pattern has no length bound for the read's margin to cover.
func TestDispatch_OneShotPrivateKeyAcrossTheReadBounds(t *testing.T) {
	body := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 80<<10/32)
	begin, end := "-----BEGIN PRIVATE KEY-----\n", "\n-----END PRIVATE KEY-----\n"
	target := &oneShotTarget{finishAt: 0, rc: "1",
		stdout: strings.Repeat("x", registry.MaxOneShotOutput-1024) + "\n" + begin + body + end + "after",
		stderr: begin + body + end + "fatal: bad key"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot()); err == nil {
		t.Fatal("Dispatch succeeded, want agent_exited")
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	for name, got := range map[string]string{"output": task.Output, "stderr": task.OutputTail} {
		if strings.Contains(got, "MIIEvQIB") || strings.Contains(got, "PRIVATE KEY") {
			t.Errorf("%s keeps part of the key: ...%q", name, got[max(0, len(got)-200):])
		}
		if !strings.Contains(got, "[withheld: part of a private key]") {
			t.Errorf("%s has no withheld note", name)
		}
	}
	if !strings.HasSuffix(task.OutputTail, "fatal: bad key") {
		t.Errorf("stderr lost what follows the key: %q", task.OutputTail)
	}
}

// A credential the run was started with and another vault value that
// overlap in the output, one's tail the other's head, are redacted
// together (LOOM-184's rule): redacting the run's values first, then the
// vault's, left the part of the second past the overlap (review of #608,
// rv-finish1219b round 1).
func TestDispatch_OneShotRedactsOverlappingCredentialsTogether(t *testing.T) {
	const old, fresh = "tok-alpha-1234567890", "1234567890-beta-tok"
	target := &oneShotTarget{finishAt: 1, rc: "1", stdout: "seen tok-alpha-1234567890-beta-tok\n", stderr: "401 tok-alpha-1234567890-beta-tok"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	id := uuid.NewString()
	if err := store.CreateCredential(context.Background(), &registry.Credential{ID: id, Name: "MY_TOKEN", Value: old}); err != nil {
		t.Fatal(err)
	}
	target.onStart = func() {
		if err := store.SetCredentialValue(context.Background(), id, fresh); err != nil {
			t.Error(err)
		}
	}
	if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot()); err == nil {
		t.Fatal("Dispatch succeeded, want agent_exited")
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	for name, got := range map[string]string{"output": task.Output, "stderr": task.OutputTail} {
		if strings.Contains(got, "beta") || strings.Contains(got, "alpha") {
			t.Errorf("%s keeps part of a credential: %q", name, got)
		}
	}
}

// An unterminated private key in a failed run's stderr is withheld even
// when the key and what follows it are longer than the stored tail: the
// tail was cut before the withholding, which then saw no BEGIN marker and
// kept the key's last bytes (review of #608, rv-finish1219b round 1).
func TestDispatch_OneShotUnterminatedKeyLongerThanTheStderrTail(t *testing.T) {
	body := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n", 6<<10/33)
	target := &oneShotTarget{finishAt: 0, rc: "1", stdout: "ok\n",
		stderr: "loading key\n-----BEGIN PRIVATE KEY-----\n" + body + "error: killed while printing\n"}
	store, ws, _, r := oneShotRouter(t, oneShotAgent(), target)
	if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithOneShot()); err == nil {
		t.Fatal("Dispatch succeeded, want agent_exited")
	}
	task := oneShotTasks(t, store, ws.ID)[0]
	if strings.Contains(task.OutputTail, "MIIEvQIB") || strings.Contains(task.OutputTail, "AASC") {
		t.Errorf("stderr keeps part of the key: ...%q", task.OutputTail[max(0, len(task.OutputTail)-200):])
	}
	if !strings.Contains(task.OutputTail, "[withheld: part of a private key]") {
		t.Errorf("stderr has no withheld note (%d bytes)", len(task.OutputTail))
	}
}
