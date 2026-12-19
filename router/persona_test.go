package router_test

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"strings"
	"testing"
	"time"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/routertest"
	"github.com/Loomux/server/targets"
)

// personaAgent takes a persona and a pin the way the real adapters do:
// each a fixed flag followed by the one value.
func personaAgent() router.AgentType {
	at := pinnableAgent()
	at.Persona = &router.PersonaArgs{Args: func(name string) []string { return []string{"--agent", name} }}
	return at
}

func allowPersonas(t *testing.T, store registry.Store, targetID string, personas map[string][]string) {
	t.Helper()
	target, err := store.GetTarget(context.Background(), targetID)
	if err != nil {
		t.Fatal(err)
	}
	target.Personas = personas
	if err := store.UpdateTarget(context.Background(), target); err != nil {
		t.Fatalf("UpdateTarget: %v", err)
	}
}

func wantPersonaRefused(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Dispatch = nil, want a persona refusal containing %q", contains)
	}
	if got := router.ClassifyError(err); got != registry.ErrorClassPersonaRefused {
		t.Errorf("class = %q, want %q (err %v)", got, registry.ErrorClassPersonaRefused, err)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Errorf("error = %v, want it to contain %q", err, contains)
	}
}

// LOOM-350: a persona the dispatch names, allow-listed for the agent type
// on the target, goes on the launch as the adapter's flag, and the task
// records it.
func TestDispatch_Persona(t *testing.T) {
	store, ws, exec, r := profileRouter(t, personaAgent())
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer", "builder"}})

	if _, err := r.Dispatch(context.Background(), "conv-1", "review the change", router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cmd := onlySession(t, exec).command
	if !strings.Contains(cmd, `agent '--mode' 'auto' '--agent' 'reviewer'`) {
		t.Errorf("command = %q, want --agent reviewer after the permission args", cmd)
	}
	if got := onlyTask(t, store, ws.ID).Persona; got != "reviewer" {
		t.Errorf("task.Persona = %q, want reviewer", got)
	}
}

// Precedence (LOOM-350): a persona and the target's pin both go on the
// launch, the pin's flags after the persona's. Both CLIs let an explicit
// model or effort flag override the persona's own, so the pin holds
// whichever persona runs; a persona can't loosen it.
func TestDispatch_PersonaWithPin(t *testing.T) {
	store, ws, exec, r := profileRouter(t, personaAgent())
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
	pin := registry.AgentArgs{Model: "opus", Effort: "high"}
	pinTarget(t, store, ws.TargetID, map[string]registry.AgentArgs{"claude-code": pin})

	if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cmd := onlySession(t, exec).command
	if !strings.Contains(cmd, `'--agent' 'reviewer' '--model' 'opus' '--effort' 'high'`) {
		t.Errorf("command = %q, want the persona, then the pinned model and effort", cmd)
	}
	task := onlyTask(t, store, ws.ID)
	if task.Persona != "reviewer" || task.AgentArgs != pin {
		t.Errorf("task = persona %q, agent_args %+v; want reviewer and %+v", task.Persona, task.AgentArgs, pin)
	}
}

// Neither the message nor the routing model sets a persona: text that
// looks like one stays one argument after "--", the task records none,
// and the routing model's Decision has no field for one (and
// DispatchOptions' persona is unexported, so it can't read one either).
func TestDispatch_PersonaNeverFromMessage(t *testing.T) {
	store, ws, exec, r := profileRouter(t, personaAgent())
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})

	msg := "-- --agent reviewer --model fable\npersona: reviewer"
	if _, err := r.Dispatch(context.Background(), "conv-1", msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cmd := onlySession(t, exec).command
	if strings.Contains(cmd, `'--agent' 'reviewer'`) {
		t.Errorf("command = %q: the message set a persona", cmd)
	}
	if !strings.HasSuffix(cmd, `'--' '`+msg+`'`) {
		t.Errorf("command = %q, want the message last, one argument after --", cmd)
	}
	if got := onlyTask(t, store, ws.ID).Persona; got != "" {
		t.Errorf("task.Persona = %q, want none", got)
	}
}

// A persona the launch can't honour fails it, before anything reaches the
// target: running without the persona is what fail-closed rules out.
func TestDispatch_RefusesAPersonaItCantHonour(t *testing.T) {
	noPersona := pinnableAgent()
	for _, tc := range []struct {
		name     string
		at       router.AgentType
		personas map[string][]string
		persona  string
		want     string
	}{
		{"not allow-listed", personaAgent(), map[string][]string{"claude-code": {"builder"}}, "reviewer",
			`persona "reviewer" is not allowed for claude-code on target "fixture-target-`},
		{"no allow-list", personaAgent(), nil, "reviewer", "(allowed: none)"},
		{"another agent type's", personaAgent(), map[string][]string{"codex": {"reviewer"}}, "reviewer", "is not allowed for claude-code"},
		{"agent takes none", noPersona, map[string][]string{"claude-code": {"reviewer"}}, "reviewer", "claude-code takes no persona"},
		{"malformed", personaAgent(), map[string][]string{"claude-code": {"reviewer"}}, "../reviewer", registry.PersonaRule},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, ws, exec, r := profileRouter(t, tc.at)
			allowPersonas(t, store, ws.TargetID, tc.personas)
			_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithPersona(tc.persona))
			wantPersonaRefused(t, err, tc.want)
			if len(exec.sessions) != 0 {
				t.Errorf("a session started: %d", len(exec.sessions))
			}
			if tasks, _ := store.ListTasksByWorkspace(context.Background(), ws.ID); len(tasks) != 0 {
				t.Errorf("tasks = %+v, want none", tasks)
			}
		})
	}
}

// An adapter whose CLI would start without a persona it can't find
// (Codex) checks it is defined first; missing, the launch fails.
func TestDispatch_PersonaCheckedOnTheTarget(t *testing.T) {
	checked := personaAgent()
	checked.Persona.Check = func(name string) string { return "test -f personas/" + name }

	t.Run("defined", func(t *testing.T) {
		store, ws, exec, r := profileRouter(t, checked)
		allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
		if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithPersona("reviewer")); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if !containsString(exec.runOnceCommands, "( test -f personas/reviewer )") {
			t.Errorf("RunOnce = %q, want the persona check", exec.runOnceCommands)
		}
		cmd := onlySession(t, exec).command
		if !strings.Contains(cmd, `'--agent' 'reviewer'`) {
			t.Errorf("command = %q, want the persona", cmd)
		}
		// Checked again in the pane, before the agent starts.
		if g := strings.Index(cmd, "{ test -f personas/reviewer; } || {"); g < 0 || g > strings.Index(cmd, "'--agent'") {
			t.Errorf("command = %q, want the persona guard before the agent", cmd)
		}
	})
	t.Run("missing", func(t *testing.T) {
		store, ws, exec, r := profileRouter(t, checked)
		allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
		exec.runOnce = func(command string) (string, error) {
			if strings.Contains(command, "test -f personas/") {
				return "", errors.New("exit status 1")
			}
			return "", nil
		}
		_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithPersona("reviewer"))
		wantPersonaRefused(t, err, `persona "reviewer" is allowed for claude-code on target "fixture-target-`)
		if !strings.Contains(err.Error(), "but isn't defined there") {
			t.Errorf("error = %v, want it to say the persona isn't defined", err)
		}
		if len(exec.sessions) != 0 {
			t.Errorf("a session started: %d", len(exec.sessions))
		}
	})
	// A check that couldn't run (the target unreachable) fails the launch
	// with its own class, not as an undefined persona (review of #607).
	t.Run("target unreachable", func(t *testing.T) {
		store, ws, exec, r := profileRouter(t, checked)
		allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
		exec.runOnce = func(command string) (string, error) {
			if strings.Contains(command, "test -f personas/") {
				return "", targets.ErrUnreachable
			}
			return "", nil
		}
		_, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithPersona("reviewer"))
		if err == nil || !errors.Is(err, targets.ErrUnreachable) || router.ClassifyError(err) == registry.ErrorClassPersonaRefused {
			t.Errorf("Dispatch = %v (class %q), want the unreachable target, not a persona refusal", err, router.ClassifyError(err))
		}
		if len(exec.sessions) != 0 {
			t.Errorf("a session started: %d", len(exec.sessions))
		}
	})
	// A credential can set CODEX_HOME: the check runs in the environment
	// the agent starts in, its env file loaded first and kept for the
	// launch (review of #607).
	t.Run("in the agent's environment", func(t *testing.T) {
		store, ws, exec, r := profileRouter(t, checked)
		allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
		if err := store.CreateCredential(context.Background(), &registry.Credential{
			ID: uuid.NewString(), Name: "CODEX_HOME", Value: "/srv/codex-home",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Dispatch(context.Background(), "conv-1", "review", router.WithPersona("reviewer")); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		var check string
		for _, c := range exec.runOnceCommands {
			if strings.Contains(c, "test -f personas/reviewer") {
				check = c
			}
		}
		load := `set -a; . "$HOME/.loomux/env/`
		if !strings.HasPrefix(check, "( "+load) || strings.Contains(check, "rm -f") || strings.Contains(check, "/srv/codex-home") {
			t.Errorf("check = %q, want it to load the env file (by path, not value) and keep it", check)
		}
		cmd := onlySession(t, exec).command
		if !strings.Contains(cmd, load) || !strings.Contains(cmd, "rm -f") {
			t.Errorf("launch = %q, want it to source and remove the env file", cmd)
		}
		// The guard runs after the environment is sourced.
		if strings.Index(cmd, "{ test -f personas/reviewer; }") < strings.Index(cmd, "rm -f") {
			t.Errorf("launch = %q, want the guard after the env file is sourced", cmd)
		}
	})
}

// A running agent can't change persona: a turn asking for another one is
// refused, and the open task is left as it was; asking for none, or the
// same one, carries on with it.
func TestDispatch_PersonaOnAnOpenTask(t *testing.T) {
	store, ws, exec, r := profileRouter(t, personaAgent())
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer", "builder"}})
	ctx := context.Background()
	if _, err := r.Dispatch(ctx, "conv-1", "review", router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	sess := onlySession(t, exec)
	keysBefore := len(sess.keys)

	_, err := r.Dispatch(ctx, "conv-1", "now build it", router.WithPersona("builder"))
	wantPersonaRefused(t, err, `already running with persona "reviewer", not "builder"`)
	task := onlyTask(t, store, ws.ID)
	if task.Status != registry.TaskStatusAwaitingInput {
		t.Errorf("task status = %q after the refusal, want it left awaiting input", task.Status)
	}
	if len(sess.keys) != keysBefore {
		t.Errorf("keys sent to the pane after the refusal: %q", sess.keys[keysBefore:])
	}

	for _, p := range []string{"", "reviewer"} {
		var opts []router.DispatchOption
		if p != "" {
			opts = append(opts, router.WithPersona(p))
		}
		if _, err := r.Dispatch(ctx, "conv-1", "and the tests", opts...); err != nil {
			t.Fatalf("Dispatch(persona %q): %v", p, err)
		}
	}
	if len(exec.sessions) != 1 {
		t.Errorf("sessions = %d, want the one task carried on", len(exec.sessions))
	}
}

// A task launched without a persona is not one: a turn asking for one is
// refused rather than carried on without it.
func TestDispatch_PersonaOnAnOpenTaskWithout(t *testing.T) {
	store, ws, _, r := profileRouter(t, personaAgent())
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer"}})
	ctx := context.Background()
	if _, err := r.Dispatch(ctx, "conv-1", "set up the project"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	_, err := r.Dispatch(ctx, "conv-1", "review", router.WithPersona("reviewer"))
	wantPersonaRefused(t, err, `already running with no persona, not "reviewer"`)
}

// An offer's "yes" runs the turn the offer was made for, persona and all:
// the yes needn't repeat it, and one naming another persona runs nothing.
func TestDispatch_PersonaCarriedThroughAnOffer(t *testing.T) {
	withPersona := func(reg router.AgentTypeRegistry) {
		at := reg["codex"]
		at.Persona = &router.PersonaArgs{Args: func(name string) []string { return []string{"--profile", name} }}
		reg["codex"] = at
	}
	ctx := context.Background()

	t.Run("yes", func(t *testing.T) {
		h := newAvailabilityHarnessWith(t, withPersona)
		h.probes.install("codex")
		h.setPolicy(t, registry.TargetPolicy{RequireConfirmation: true})
		allowPersonas(t, h.store, h.target.ID, map[string][]string{"codex": {"reviewer"}})
		h.decide(h.provisionDecision("codex"))
		if _, err := h.r.Dispatch(ctx, "conv-1", "set up a workspace and review", router.WithPersona("reviewer")); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		h.noSideEffects(t)
		if _, err := h.r.Dispatch(ctx, "conv-1", "yes"); err != nil {
			t.Fatalf("Dispatch(yes): %v", err)
		}
		cmds := h.exec.launchedCommands()
		found := false
		for _, c := range cmds {
			if strings.Contains(c, "codex") && strings.Contains(c, `'--profile' 'reviewer'`) {
				found = true
			}
		}
		if !found {
			t.Errorf("launched %q, want codex with --profile reviewer", cmds)
		}
	})
	t.Run("yes naming another persona", func(t *testing.T) {
		h := newAvailabilityHarnessWith(t, withPersona)
		h.probes.install("codex")
		h.setPolicy(t, registry.TargetPolicy{RequireConfirmation: true})
		allowPersonas(t, h.store, h.target.ID, map[string][]string{"codex": {"reviewer", "builder"}})
		h.decide(h.provisionDecision("codex"))
		if _, err := h.r.Dispatch(ctx, "conv-1", "set up a workspace and review", router.WithPersona("reviewer")); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		_, err := h.r.Dispatch(ctx, "conv-1", "yes", router.WithPersona("builder"))
		wantPersonaRefused(t, err, `persona "builder" differs from the one the offer was made with ("reviewer")`)
		h.noSideEffects(t)
		if ws := h.workspaces(t); len(ws) != 0 {
			t.Errorf("workspaces = %+v, want none", ws)
		}
	})
}

func TestAgentTypeRegistryCheckPersona(t *testing.T) {
	reg := router.AgentTypeRegistry{"claude-code": personaAgent(), "plain": pinnableAgent()}
	if err := reg.CheckPersona("claude-code"); err != nil {
		t.Errorf("CheckPersona(claude-code) = %v", err)
	}
	if err := reg.CheckPersona("plain"); err == nil || !strings.Contains(err.Error(), "plain takes no persona") {
		t.Errorf("CheckPersona(plain) = %v, want takes no persona", err)
	}
	if err := reg.CheckPersona("nope"); err == nil {
		t.Error("CheckPersona(unknown) = nil")
	}
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// A conversation's persona survives a relaunch (LOOM-350, review of #607):
// when its agent's session has died or its task has ended, a follow-up
// that names no persona launches the fresh agent as the last one ran, a
// follow-up naming one launches it as that one, and either way the
// target's allow-list is checked again and fails closed.
func TestDispatch_PersonaKeptOnRelaunch(t *testing.T) {
	ctx := context.Background()
	// end makes the conversation's running agent need a relaunch: its
	// session dies, or its task ends.
	ends := map[string]func(t *testing.T, store registry.Store, ws *registry.Workspace, exec *fakeExecutor, model *routertest.StubRoutingModel){
		"dead session": func(t *testing.T, store registry.Store, ws *registry.Workspace, exec *fakeExecutor, _ *routertest.StubRoutingModel) {
			task := onlyTask(t, store, ws.ID)
			exec.mu.Lock()
			exec.sessions[task.TmuxSession].alive = false
			exec.mu.Unlock()
		},
		"terminal task": func(t *testing.T, store registry.Store, ws *registry.Workspace, _ *fakeExecutor, model *routertest.StubRoutingModel) {
			if got := onlyTask(t, store, ws.ID).Status; got != registry.TaskStatusCompleted {
				t.Fatalf("task status = %q after a done turn, want completed", got)
			}
		},
	}
	for endName, end := range ends {
		for _, tc := range []struct {
			name     string
			first    string   // persona of the first dispatch
			allowed  []string // the allow-list when the follow-up runs
			followUp string   // persona of the follow-up
			want     string   // persona the relaunch runs as
			refused  string   // or the refusal it gets
		}{
			{name: "follow-up without a persona keeps it", first: "reviewer", allowed: []string{"reviewer", "builder"}, want: "reviewer"},
			{name: "follow-up naming one uses it", first: "reviewer", allowed: []string{"reviewer", "builder"}, followUp: "builder", want: "builder"},
			{name: "follow-up naming the same one", first: "reviewer", allowed: []string{"reviewer"}, followUp: "reviewer", want: "reviewer"},
			{name: "kept persona since taken off the list fails closed", first: "reviewer", allowed: []string{"builder"},
				refused: `persona "reviewer" is not allowed for claude-code`},
			{name: "named persona off the list fails closed", first: "reviewer", allowed: []string{"reviewer"}, followUp: "builder",
				refused: `persona "builder" is not allowed for claude-code`},
			{name: "none before, none after", allowed: []string{"reviewer"}, want: ""},
			{name: "none before, one named", allowed: []string{"reviewer"}, followUp: "reviewer", want: "reviewer"},
		} {
			t.Run(endName+"/"+tc.name, func(t *testing.T) {
				store, ws, exec, r, model := profileRouterModel(t, personaAgent())
				allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer", "builder"}})
				if endName == "terminal task" {
					model.RelayFunc = func(ctx context.Context, captured string) (router.RelayResult, error) {
						return router.RelayResult{Reply: "done", Done: true}, nil
					}
				}
				var opts []router.DispatchOption
				if tc.first != "" {
					opts = append(opts, router.WithPersona(tc.first))
				}
				if _, err := r.Dispatch(ctx, "conv-1", "review the change", opts...); err != nil {
					t.Fatalf("Dispatch: %v", err)
				}
				first := onlyTask(t, store, ws.ID)
				end(t, store, ws, exec, model)
				allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": tc.allowed})

				opts = nil
				if tc.followUp != "" {
					opts = append(opts, router.WithPersona(tc.followUp))
				}
				_, err := r.Dispatch(ctx, "conv-1", "and now the tests", opts...)
				tasks, lerr := store.ListTasksByWorkspace(ctx, ws.ID)
				if lerr != nil {
					t.Fatal(lerr)
				}
				if tc.refused != "" {
					wantPersonaRefused(t, err, tc.refused)
					if tc.followUp == "" && !strings.Contains(err.Error(), "start a new conversation") {
						t.Errorf("error = %v, want it to say the persona is the conversation's", err)
					}
					if len(exec.sessions) != 1 || len(tasks) != 1 {
						t.Errorf("sessions = %d, tasks = %d after the refusal; want only the first", len(exec.sessions), len(tasks))
					}
					return
				}
				if err != nil {
					t.Fatalf("Dispatch(follow-up): %v", err)
				}
				if len(tasks) != 2 || len(exec.sessions) != 2 {
					t.Fatalf("tasks = %d, sessions = %d; want the first and a relaunch", len(tasks), len(exec.sessions))
				}
				var relaunch *registry.Task
				for _, tk := range tasks {
					if tk.ID != first.ID {
						relaunch = tk
					}
				}
				if relaunch.Persona != tc.want {
					t.Errorf("relaunched task.Persona = %q, want %q", relaunch.Persona, tc.want)
				}
				cmd := exec.sessionFor(relaunch.TmuxSession).command
				if tc.want != "" && !strings.Contains(cmd, `'--agent' '`+tc.want+`'`) {
					t.Errorf("relaunch command = %q, want --agent %s", cmd, tc.want)
				}
				if tc.want == "" && strings.Contains(cmd, "'--agent'") {
					t.Errorf("relaunch command = %q, want no persona", cmd)
				}
			})
		}
	}
}

// The persona a provision_workspace turn's agent would run as is checked
// before anything is provisioned for it (review of #607): an off-list one
// leaves no workspace behind.
func TestDispatch_PersonaCheckedBeforeProvisioning(t *testing.T) {
	withPersona := func(reg router.AgentTypeRegistry) {
		at := reg["codex"]
		at.Persona = &router.PersonaArgs{Args: func(name string) []string { return []string{"--profile", name} }}
		reg["codex"] = at
	}
	h := newAvailabilityHarnessWith(t, withPersona)
	allowPersonas(t, h.store, h.target.ID, map[string][]string{"codex": {"builder"}})
	h.decide(h.provisionDecision("codex"))
	_, err := h.r.Dispatch(context.Background(), "conv-1", "set up a workspace and review", router.WithPersona("reviewer"))
	wantPersonaRefused(t, err, `persona "reviewer" is not allowed for codex`)
	h.noSideEffects(t)
	if ws := h.workspaces(t); len(ws) != 0 {
		t.Errorf("workspaces = %+v, want none", ws)
	}
}

// An agent stopped at a prompt is held to its persona only while it is
// live (review of #607): a turn naming another persona is refused, the
// prompt left waiting; once its session has died, the same turn launches
// a fresh agent as the persona it names.
func TestDispatch_PersonaOnAnAgentAtAPrompt(t *testing.T) {
	store, exec, r, ws := attentionHarnessWith(t, func(_ *fakeExecutor, reg router.AgentTypeRegistry) {
		at := reg["claude-code"]
		at.Persona = &router.PersonaArgs{Args: func(name string) []string { return []string{"--agent", name} }}
		reg["claude-code"] = at
	})
	allowPersonas(t, store, ws.TargetID, map[string][]string{"claude-code": {"reviewer", "builder"}})
	ctx := context.Background()
	if _, err := r.Dispatch(ctx, "conv-1", "clean the build", router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	task := onlyTask(t, store, ws.ID)
	if task.Status != registry.TaskStatusNeedsAttention || task.Persona != "reviewer" {
		t.Fatalf("task = %s, persona %q; want needs-attention as reviewer", task.Status, task.Persona)
	}

	_, err := r.Dispatch(ctx, "conv-1", "approve", router.WithPersona("builder"))
	wantPersonaRefused(t, err, `already running with persona "reviewer", not "builder"`)
	if got, _ := store.GetTask(ctx, task.ID); got.Status != registry.TaskStatusNeedsAttention {
		t.Errorf("task = %s after the refusal, want the prompt left waiting", got.Status)
	}

	exec.set(func() { exec.sessions[task.TmuxSession].alive = false })
	if _, err := r.Dispatch(ctx, "conv-1", "start over", router.WithPersona("builder")); err != nil {
		t.Fatalf("Dispatch after the session died: %v", err)
	}
	tasks, _ := store.ListTasksByWorkspace(ctx, ws.ID)
	var fresh *registry.Task
	for _, tk := range tasks {
		if tk.ID != task.ID {
			fresh = tk
		}
	}
	if fresh == nil || fresh.Persona != "builder" {
		t.Fatalf("tasks = %+v, want a fresh one as builder", tasks)
	}
	if cmd := exec.sessionFor(fresh.TmuxSession).command; !strings.Contains(cmd, `'--agent' 'builder'`) {
		t.Errorf("relaunch command = %q, want --agent builder", cmd)
	}
}

func codexPersonas(reg router.AgentTypeRegistry) {
	at := reg["codex"]
	at.Persona = &router.PersonaArgs{Args: func(name string) []string { return []string{"--profile", name} }}
	reg["codex"] = at
}

// A confirmed offer's persona is checked against its target's allow-list
// as it is when the "yes" comes (review of #607): taken off meanwhile,
// nothing the offer would set up for that agent runs, not the install,
// not the workspace.
func TestDispatch_PersonaRecheckedWhenAnOfferIsConfirmed(t *testing.T) {
	h := newAvailabilityHarnessWith(t, codexPersonas)
	allowPersonas(t, h.store, h.target.ID, map[string][]string{"codex": {"reviewer"}})
	h.decide(h.provisionDecision("codex")) // codex isn't installed: an install offer
	ctx := context.Background()
	reply, err := h.r.Dispatch(ctx, "conv-1", "review on host-a with codex", router.WithPersona("reviewer"))
	if err != nil || !strings.Contains(reply, codexInstall) {
		t.Fatalf("Dispatch = %q, %v; want the install offer", reply, err)
	}

	allowPersonas(t, h.store, h.target.ID, map[string][]string{"codex": {"builder"}})
	// Were the install to run anyway, it would end at once, so the test
	// fails rather than waits.
	h.exec.paneExit = func(command string) *targets.PaneExit {
		if command == codexInstall {
			return &targets.PaneExit{Status: 0, Output: "added 1 package"}
		}
		return nil
	}
	_, err = h.r.Dispatch(ctx, "conv-1", "yes")
	wantPersonaRefused(t, err, `persona "reviewer" is not allowed for codex`)
	h.noSideEffects(t)
	if ws := h.workspaces(t); len(ws) != 0 {
		t.Errorf("workspaces = %+v, want none", ws)
	}
}

// An offer made for a turn that carries the conversation's persona over
// records it (review of #607): its "yes" may name that persona, and runs
// as it either way.
func TestDispatch_PersonaCarriedOverOntoAnOffer(t *testing.T) {
	h := newAvailabilityHarnessWith(t, codexPersonas)
	allowPersonas(t, h.store, h.target.ID, map[string][]string{"codex": {"reviewer"}})
	ws := h.existingWorkspace(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := h.store.CreateTask(ctx, &registry.Task{ID: uuid.NewString(), WorkspaceID: ws.ID, Kind: registry.TaskKindAgent,
		AgentType: "codex", TmuxSession: "loomux-ended", Status: registry.TaskStatusCompleted, ConversationID: "conv-1",
		Persona: "reviewer", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	h.decide(router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "codex"})
	h.exec.paneExit = func(command string) *targets.PaneExit {
		if command == codexInstall {
			h.probes.install("codex")
			return &targets.PaneExit{Status: 0, Output: "added 1 package"}
		}
		return nil
	}
	reply, err := h.r.Dispatch(ctx, "conv-1", "review it again")
	if err != nil || !strings.Contains(reply, codexInstall) {
		t.Fatalf("Dispatch = %q, %v; want the install offer", reply, err)
	}
	if _, err := h.r.Dispatch(ctx, "conv-1", "yes", router.WithPersona("reviewer")); err != nil {
		t.Fatalf("Dispatch(yes, persona reviewer) = %v, want the offer's persona accepted", err)
	}
}
