package router_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/targets"
)

// fakeSession records what was done to a session created by fakeExecutor.
type fakeSession struct {
	dir     string
	command string
	alive   bool
	// cols and rows are the pane size the session was created at; 0 for
	// a session the fake didn't size (NewSession's default).
	cols, rows int
	keys       []string
	// namedKeys are keys sent by name (SendKey), e.g. "Escape".
	namedKeys []string
}

// fakeExecutor is an in-memory targets.TargetExecutor for router's fast
// unit tests — no real tmux involved. When unreachable is true, every
// operation returns targets.ErrUnreachable.
type fakeExecutor struct {
	mu          sync.Mutex
	sessions    map[string]*fakeSession
	unreachable bool
	// capture is what CapturePane returns for every live session —
	// constant by design, so the idle-heuristic completion detector
	// treats it as "gone quiet" almost immediately.
	capture string
	// runOnceOutput/runOnceErr control RunOnce's return — used by the
	// version-check tests. Constant across calls; no per-command
	// scripting needed since a test only ever exercises one version
	// command at a time.
	runOnceOutput string
	runOnceErr    error
	// fileExists controls FileExists's return for every path — a fast
	// unit test exercising TierMarker (LOOM-32) sets this true to
	// simulate "the hook already touched the marker," so
	// completion.MarkerWatcher.Wait returns on its very first poll
	// instead of blocking forever (no real hook script runs against
	// this fake).
	fileExists bool
	// captureErr, when set, is returned by CapturePane — failing the
	// idle detector's Wait mid-turn. killErr, when set, is returned by
	// KillSession — failing orchestrator.Complete. Both let a test fail
	// provisioning *after* the session launched (LOOM-63 review).
	captureErr error
	killErr    error
	// hasSessionErr, when set, is HasSession's error: tmux couldn't be
	// asked (LOOM-318 review), as opposed to unreachable or "not there".
	hasSessionErr error
	// paneExit, when set, is called with a session's launch command and
	// returns what PaneExited reports for it — simulating that process
	// (an agent CLI that isn't installed, a provisioning script, a
	// one-shot command) having exited, LOOM-71. nil, or a nil return,
	// means "still running": every pre-LOOM-71 test's behavior.
	paneExit func(command string) *targets.PaneExit
	// runOnce, when set, replaces runOnceOutput/runOnceErr with a
	// per-command answer — e.g. an agent CLI probe that answers
	// differently before and after an install.
	runOnce func(command string) (string, error)
	// runOnceCommands is every script RunOnce was given, in order.
	runOnceCommands []string
	// socket is TmuxSocket's answer; "" is targets.DefaultTmuxSocket.
	socket string
	// captureFunc, when set, replaces capture with a fresh value per call
	// (e.g. output that never goes quiet). onSendKeys, when set, runs
	// after every successful SendKeys (e.g. to cancel a request mid-turn).
	captureFunc func() string
	onSendKeys  func()
	// onSendKey, when set, runs as SendKey starts, outside e.mu; a
	// non-nil error fails the key (LOOM-266: a takeover while a prompt's
	// answer is typed).
	onSendKey func() error
	// onWaiting, when set, runs once, at the first CapturePane,
	// FileExists or PaneExited after a SendKeys: the turn's message is
	// in and its wait has begun (e.g. to cancel a request during the
	// wait, not while the send is still recording itself).
	onWaiting func()
	sent      bool
	waited    bool
	// unreachableFor makes the next that many HasSession calls fail as
	// unreachable (a target that comes back).
	unreachableFor int
	// onUnreachable, when set, runs in each call unreachableFor fails.
	onUnreachable func()
}

func newFakeExecutor() *fakeExecutor {
	return &fakeExecutor{sessions: make(map[string]*fakeSession), capture: "fake pane output"}
}

func (e *fakeExecutor) factory() func(*registry.Target) (targets.TargetExecutor, error) {
	return func(*registry.Target) (targets.TargetExecutor, error) {
		return e, nil
	}
}

func (e *fakeExecutor) sessionFor(name string) *fakeSession {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sessions[name]
}

func (e *fakeExecutor) NewSession(ctx context.Context, session, dir, command string) error {
	if e.unreachable {
		return targets.ErrUnreachable
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessions[session] = &fakeSession{dir: dir, command: unwrapCommand(command), alive: true}
	return nil
}

func (e *fakeExecutor) NewSessionSize(ctx context.Context, session, dir, command string, cols, rows int) error {
	if e.unreachable {
		return targets.ErrUnreachable
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sessions[session] = &fakeSession{dir: dir, command: unwrapCommand(command), alive: true, cols: cols, rows: rows}
	return nil
}

// unwrapCommand is the command a command task's pane wraps to report its
// own exit status (orchestrator.wrapCommand, LOOM-136), so tests see and
// match what was asked for.
func unwrapCommand(command string) string {
	const head, tail = "trap : INT QUIT\n(\n", "\n)\n__loomux_s=$?"
	if i := strings.LastIndex(command, tail); strings.HasPrefix(command, head) && i > 0 {
		return command[len(head):i]
	}
	return command
}

func (e *fakeExecutor) HasSession(ctx context.Context, session string) (bool, error) {
	if e.unreachable {
		return false, targets.ErrUnreachable
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unreachableFor > 0 {
		e.unreachableFor--
		if e.onUnreachable != nil {
			e.onUnreachable()
		}
		return false, targets.ErrUnreachable
	}
	if e.hasSessionErr != nil {
		return false, e.hasSessionErr
	}
	s, ok := e.sessions[session]
	return ok && s.alive, nil
}

// PasteText records the text with the typed keys: to the tests both are
// what reached the pane.
func (e *fakeExecutor) PasteText(ctx context.Context, target, text string, enter bool) error {
	return e.SendKeys(ctx, target, text, enter)
}

func (e *fakeExecutor) SendKeys(ctx context.Context, target, keys string, enter bool) error {
	if e.unreachable {
		return targets.ErrUnreachable
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.sessions[target]
	if !ok || !s.alive {
		return fmt.Errorf("fakeExecutor: no such session %q", target)
	}
	s.keys = append(s.keys, keys)
	e.sent = true
	if e.onSendKeys != nil {
		defer e.onSendKeys()
	}
	return nil
}

func (e *fakeExecutor) SendKey(ctx context.Context, target, key string) error {
	if e.unreachable {
		return targets.ErrUnreachable
	}
	e.mu.Lock()
	hook := e.onSendKey
	e.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.sessions[target]
	if !ok || !s.alive {
		return fmt.Errorf("fakeExecutor: no such session %q", target)
	}
	s.namedKeys = append(s.namedKeys, key)
	return nil
}

// waiting runs onWaiting the first time the wait asks about the pane.
// Outside e.mu: a cancellation may interrupt the agent through e.
func (e *fakeExecutor) waiting() {
	e.mu.Lock()
	run := e.onWaiting != nil && e.sent && !e.waited
	if run {
		e.waited = true
	}
	f := e.onWaiting
	e.mu.Unlock()
	if run {
		f()
	}
}

func (e *fakeExecutor) CapturePane(ctx context.Context, target string) (string, error) {
	e.waiting()
	if e.unreachable {
		return "", targets.ErrUnreachable
	}
	if e.captureErr != nil {
		return "", e.captureErr
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.sessions[target]; !ok {
		return "", fmt.Errorf("fakeExecutor: no such session %q", target)
	}
	if e.captureFunc != nil {
		return e.captureFunc(), nil
	}
	return e.capture, nil
}

func (e *fakeExecutor) DetachClients(ctx context.Context, session string) error {
	if e.unreachable {
		return targets.ErrUnreachable
	}
	return nil
}

func (e *fakeExecutor) KillSession(ctx context.Context, session string) error {
	if e.unreachable {
		return targets.ErrUnreachable
	}
	if e.killErr != nil {
		return e.killErr
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.sessions[session]
	if !ok {
		return fmt.Errorf("fakeExecutor: no such session %q", session)
	}
	s.alive = false
	return nil
}

func (e *fakeExecutor) Close() error { return nil }

// FileExists returns fileExists for every path — false by default,
// which preserves every existing test's behavior (they configure
// TierIdle via shortIdleAgentTypes and never poll FileExists at all).
// RemoveFile is a trivial stub; no test needs to observe its effect.
func (e *fakeExecutor) FileExists(ctx context.Context, path string) (bool, error) {
	e.waiting()
	if e.unreachable {
		return false, targets.ErrUnreachable
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fileExists, nil
}
func (e *fakeExecutor) RemoveFile(ctx context.Context, path string) error { return nil }

func (e *fakeExecutor) RunOnce(ctx context.Context, command string) (string, error) {
	if e.unreachable {
		return "", targets.ErrUnreachable
	}
	e.mu.Lock()
	e.runOnceCommands = append(e.runOnceCommands, command)
	e.mu.Unlock()
	if e.runOnce != nil {
		return e.runOnce(command)
	}
	return e.runOnceOutput, e.runOnceErr
}

func (e *fakeExecutor) TmuxSocket() string {
	if e.socket != "" {
		return e.socket
	}
	return targets.DefaultTmuxSocket
}

func (e *fakeExecutor) PaneExited(ctx context.Context, target string) (*targets.PaneExit, error) {
	e.waiting()
	if e.unreachable {
		return nil, targets.ErrUnreachable
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sess, ok := e.sessions[target]
	if !ok {
		return nil, fmt.Errorf("fakeExecutor: no such session %q", target)
	}
	var exit *targets.PaneExit
	if e.paneExit != nil {
		exit = e.paneExit(sess.command)
	}
	if exit == nil && isProvisioning(sess.command) {
		// A provisioning recipe always exits (LOOM-90); unless a test
		// says otherwise it succeeds, reporting the directory it made.
		nonce := recipeNonce(sess.command)
		exit = &targets.PaneExit{Status: 0, Output: "loomux-workspace-root:" + nonce + ":/fake-root\n" +
			"loomux-workspace-path:" + nonce + ":" + fakeWorkspacePath(sess.command)}
	}
	return exit, nil
}

// isProvisioning reports whether command is a provisioning recipe.
func isProvisioning(command string) bool {
	return strings.HasPrefix(command, router.ProvisioningMarker)
}

// recipeNonce is the nonce a provisioning recipe tags its report with
// (LOOM-153), read back from the recipe as a target's shell would print it.
func recipeNonce(recipe string) string {
	m := regexp.MustCompile(`loomux-workspace-path:([0-9a-f]+):`).FindStringSubmatch(recipe)
	if m == nil {
		return ""
	}
	return m[1]
}

// fakeWorkspacePath is where the fake "provisions" the workspace a recipe
// names: /fake-root/<name>.
func fakeWorkspacePath(recipe string) string {
	first, _, _ := strings.Cut(recipe, "\n")
	fields := strings.Fields(first)
	return "/fake-root/" + fields[len(fields)-1]
}

// launchedCommands lists every session's launch command, in no
// particular order.
func (e *fakeExecutor) launchedCommands() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, s := range e.sessions {
		out = append(out, s.command)
	}
	return out
}
