package router_test

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Loomux/server/agents"
	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/credentials"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/routertest"
)

// LOOM-301: a PromptFlag profile passes the first message as one
// "--prompt=<message>" word, not "--" and a positional argument (which
// opencode would read as the directory to start in).
func TestDispatch_PromptFlag_FirstTurnIsTheFlagsValue(t *testing.T) {
	_, _, exec, r := profileRouter(t, router.AgentType{
		LaunchTemplate: "agent",
		StartupArgs:    []string{"--startup"},
		Profile:        router.LaunchProfile{PromptAsArg: true, PromptFlag: "--prompt"},
	})
	if _, err := r.Dispatch(context.Background(), "conv-1", "-starts with a dash"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	sess := onlySession(t, exec)
	if want := `agent '--startup' '--prompt=-starts with a dash'`; !strings.HasSuffix(sess.command, want) {
		t.Fatalf("command = %q, want suffix %q", sess.command, want)
	}
	if strings.Contains(sess.command, "'--'") {
		t.Errorf("command = %q, want no -- separator with a prompt flag", sess.command)
	}
	if len(sess.keys) != 0 {
		t.Errorf("keys = %q, want none on turn 1", sess.keys)
	}
}

// LOOM-301: an agent type with a LaunchSetup is launched through it: the
// script runs in the launch's environment (it sees LOOMUX_TASK_ID), can
// export more for the CLI, and execs the CLI with every argument intact.
func TestDispatch_LaunchSetupWrapsTheCLI(t *testing.T) {
	msg := "it's $(touch /tmp/pwned) `x` \"q\"\nline two"
	_, _, fe, r := profileRouter(t, router.AgentType{
		LaunchTemplate: `printf '<%s>'`,
		LaunchSetup:    `[ -n "$LOOMUX_TASK_ID" ] || exit 7; printf '[%s]' "$0"; exec "$@"`,
		Profile:        router.LaunchProfile{PromptAsArg: true, PromptFlag: "--prompt"},
	})
	if _, err := r.Dispatch(context.Background(), "conv-1", msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cmd := onlySession(t, fe).command
	if !strings.Contains(cmd, "sh -c ") {
		t.Fatalf("command = %q, want it run through sh -c and the setup script", cmd)
	}
	out, err := exec.Command("sh", "-c", cmd).Output()
	if err != nil {
		t.Fatalf("sh -c: %v (%s)", err, out)
	}
	if want := "[loomux-launch]<--prompt=" + msg + ">"; string(out) != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

// Agent types without a LaunchSetup (claude-code, codex) launch exactly as
// before: no wrapper.
func TestDispatch_NoLaunchSetupNoWrapper(t *testing.T) {
	_, _, exec, r := profileRouter(t, router.AgentType{LaunchTemplate: "agent"})
	if _, err := r.Dispatch(context.Background(), "conv-1", "x"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if cmd := onlySession(t, exec).command; strings.Contains(cmd, "sh -c") || strings.Contains(cmd, "loomux-launch") {
		t.Fatalf("command = %q, want the CLI run directly", cmd)
	}
}

// LOOM-301: with StrictModes, a target whose permission mode the agent
// type has no flags for doesn't launch it at all, rather than run it
// with its looser default; and it is refused before anything runs on the
// target (here, the CLI probe).
func TestDispatch_StrictModesRefuseAnUnlistedMode(t *testing.T) {
	store, ws, exec, r := profileRouter(t, router.AgentType{
		LaunchTemplate: "agent",
		Binary:         "agent",
		Profile: router.LaunchProfile{
			PermissionModes: map[string][]string{registry.PermissionModeAuto: {}},
			StrictModes:     true,
		},
	})
	setPermissionMode(t, store, ws, registry.PermissionModeManual)
	_, err := r.Dispatch(context.Background(), "conv-1", "do the work")
	if !errors.Is(err, router.ErrPermissionModeUnsupported) {
		t.Fatalf("Dispatch err = %v, want ErrPermissionModeUnsupported", err)
	}
	if len(exec.sessions) != 0 {
		t.Errorf("sessions = %d, want no launch", len(exec.sessions))
	}
	exec.mu.Lock()
	ran := append([]string(nil), exec.runOnceCommands...)
	exec.mu.Unlock()
	if len(ran) != 0 {
		t.Errorf("ran on the target before the refusal: %q", ran)
	}
}

// A mode the agent type lists launches as usual.
func TestDispatch_StrictModesAllowAListedMode(t *testing.T) {
	store, ws, exec, r := profileRouter(t, router.AgentType{
		LaunchTemplate: "agent",
		Profile: router.LaunchProfile{
			PermissionModes: map[string][]string{registry.PermissionModeAuto: {"--mode", "auto"}},
			StrictModes:     true,
		},
	})
	setPermissionMode(t, store, ws, registry.PermissionModeAuto)
	if _, err := r.Dispatch(context.Background(), "conv-1", "do the work"); err != nil {
		t.Fatalf("Dispatch under auto: %v", err)
	}
	if cmd := onlySession(t, exec).command; !strings.Contains(cmd, `agent '--mode' 'auto'`) {
		t.Errorf("command = %q", cmd)
	}
}

// The mode is checked again on the target row the launch is built from:
// one changed to a mode the agent can't honour after the early check
// still refuses the launch (review of #606).
func TestDispatch_StrictModesRecheckTheLaunchRow(t *testing.T) {
	store := newTestStore(t)
	ws := createFixtureWorkspace(t, store)
	setPermissionMode(t, store, ws, registry.PermissionModeAuto)
	flipping := &modeFlipStore{Store: store}
	exec := newFakeExecutor()
	at := router.AgentType{
		LaunchTemplate: "agent",
		AgentConfig:    completion.AgentConfig{Tier: completion.TierIdle, IdleTimeout: 20 * time.Millisecond},
		Profile: router.LaunchProfile{
			PermissionModes: map[string][]string{registry.PermissionModeAuto: {}},
			StrictModes:     true,
		},
	}
	agentTypes := router.AgentTypeRegistry{"": router.AgentType{AgentConfig: at.AgentConfig}, "claude-code": at}
	markerDir := t.TempDir()
	detector := completion.NewDetector(flipping, exec.factory(), agentTypes.CompletionConfig(), markerDir)
	orch := orchestrator.New(flipping, exec.factory(), detector)
	model := &routertest.StubRoutingModel{
		DecideFunc: func(ctx context.Context, message string, workspaces []router.WorkspaceSnapshot) (router.Decision, error) {
			return router.Decision{Action: router.ActionUseWorkspace, WorkspaceID: ws.ID, AgentType: "claude-code"}, nil
		},
	}
	r := router.New(flipping, orch, exec.factory(), credentials.NewResolver(flipping), agentTypes, model, markerDir)
	_, err := r.Dispatch(context.Background(), "conv-1", "do the work")
	if !errors.Is(err, router.ErrPermissionModeUnsupported) {
		t.Fatalf("Dispatch err = %v, want ErrPermissionModeUnsupported", err)
	}
	if flipping.reads < 2 {
		t.Fatalf("target read %d times; the test needs the early check and the launch row", flipping.reads)
	}
	if len(exec.sessions) != 0 {
		t.Errorf("sessions = %d, want no launch", len(exec.sessions))
	}
}

// modeFlipStore answers the first GetTarget with the stored row and
// every later one with the mode changed to manual.
type modeFlipStore struct {
	registry.Store
	reads int
}

func (s *modeFlipStore) GetTarget(ctx context.Context, id string) (*registry.Target, error) {
	t, err := s.Store.GetTarget(ctx, id)
	s.reads++
	if err == nil && s.reads > 1 {
		t.PermissionMode = registry.PermissionModeManual
	}
	return t, err
}

func setPermissionMode(t *testing.T, store registry.Store, ws *registry.Workspace, mode string) {
	t.Helper()
	target, err := store.GetTarget(context.Background(), ws.TargetID)
	if err != nil {
		t.Fatal(err)
	}
	target.PermissionMode = mode
	if err := store.UpdateTarget(context.Background(), target); err != nil {
		t.Fatalf("UpdateTarget: %v", err)
	}
}

// The opencode adapter's whole launch command: through its setup script,
// --standalone, no permission flags by default, the first message in
// --prompt, and no "--".
func TestOpenCodeLaunchCommand(t *testing.T) {
	at := agents.OpenCode()
	got := at.LaunchCommandForTest("/srv/ws", "do the work", registry.PermissionModeAuto)
	if want := `opencode '--standalone' '--prompt=do the work'`; got != want {
		t.Fatalf("launch command = %q, want %q", got, want)
	}
	if strings.Contains(got, "--auto") {
		t.Errorf("launch command %q approves everything (--auto) by default", got)
	}
	wrapped := at.WithLaunchSetupForTest(got)
	if !strings.HasPrefix(wrapped, "sh -c '") || !strings.HasSuffix(wrapped, " loomux-launch "+got) {
		t.Errorf("wrapped = %.80q…, want sh -c <setup> loomux-launch <launch>", wrapped)
	}
	// Existing adapters aren't wrapped.
	for _, other := range []router.AgentType{agents.ClaudeCode(), agents.Codex()} {
		if other.LaunchSetup != "" || other.WithLaunchSetupForTest("x") != "x" {
			t.Errorf("%s has a launch setup", other.LaunchTemplate)
		}
	}
}
