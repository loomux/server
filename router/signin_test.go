package router_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

const (
	claudeSignedOut = `{"loggedIn": false, "authMethod": "none"}`
	claudeSignedIn  = `{"loggedIn": true, "authMethod": "claude.ai", "subscriptionType": "max"}`
	signInSession   = "loomux-signin-claude-code"
)

func (p *probeScript) setAuth(bin, out string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.auth == nil {
		p.auth = map[string]string{}
	}
	p.auth[bin] = out
}

// fakeAuthDetails stands in for an adapter's Details: the method and
// plan as the test's auth output names them.
func fakeAuthDetails(out string) router.AuthDetails {
	var d router.AuthDetails
	if m := regexp.MustCompile(`"authMethod":\s*"([^"]*)"`).FindStringSubmatch(out); m != nil {
		d.Method = m[1]
	}
	if m := regexp.MustCompile(`"subscriptionType":\s*"([^"]*)"`).FindStringSubmatch(out); m != nil {
		d.Plan = m[1]
	}
	return d
}

// withSignIn gives claude-code a sign-in command, credential variables
// and auth details (LOOM-316).
func withSignIn(types router.AgentTypeRegistry) {
	at := types["claude-code"]
	check := *at.AuthCheck
	check.Details = fakeAuthDetails
	at.AuthCheck = &check
	at.SignIn = &router.SignIn{Args: []string{"auth", "login"}, CredentialEnv: []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"},
		LoginURLs: []router.LoginURL{{Host: "claude.ai", Path: "/oauth/authorize",
			Params: []string{"client_id", "response_type", "code_challenge", "state"}}}}
	types["claude-code"] = at
}

// signInHarness: claude-code installed on host-a and signed out.
func signInHarness(t *testing.T, opts ...router.Option) *availabilityHarness {
	t.Helper()
	h := newAvailabilityHarnessOpts(t, withSignIn, opts...)
	h.probes.install("claude")
	h.probes.setAuth("claude", claudeSignedOut)
	return h
}

func (h *availabilityHarness) prepare(t *testing.T, restart bool) *router.SignInResult {
	t.Helper()
	res, err := h.r.PrepareSignIn(context.Background(), h.target.ID, "claude-code", restart)
	if err != nil {
		t.Fatalf("PrepareSignIn: %v", err)
	}
	return res
}

// LOOM-316: a signed-out agent gets its own login command opened in a
// tmux session for a person to attach to, run through the probed path,
// and the session is recorded. Loomux types nothing into it.
func TestPrepareSignIn_OpensTheCLIsLogin(t *testing.T) {
	h := signInHarness(t)
	res := h.prepare(t, false)
	if !res.Opened || res.Reused {
		t.Fatalf("result = %+v, want a session opened", res)
	}
	s := h.exec.sessionFor(signInSession)
	if s == nil || !s.alive {
		t.Fatalf("no live %s session", signInSession)
	}
	// Narrow on purpose (LOOM-317): a pane the client can only grow keeps
	// the login URL's first screen whole, where the 220x50 agents use
	// would lose its top lines on a narrower attach.
	if s.cols != 80 || s.rows != 24 {
		t.Errorf("sign-in session size = %dx%d, want 80x24", s.cols, s.rows)
	}
	for _, want := range []string{"'" + fakeBinDir + "claude' 'auth' 'login'", `exec "${SHELL:-/bin/sh}"`} {
		if !strings.Contains(s.command, want) {
			t.Errorf("session command missing %q:\n%s", want, s.command)
		}
	}
	if s.dir != "" {
		t.Errorf("session dir = %q, want the user's home (empty)", s.dir)
	}
	if len(s.keys) != 0 || len(s.namedKeys) != 0 {
		t.Errorf("keys sent to the sign-in session: %q %q", s.keys, s.namedKeys)
	}
	rec := h.agentRecord(t, "claude-code")
	if rec.SignInSession != signInSession || rec.SignInStartedAt == nil || time.Since(*rec.SignInStartedAt) > time.Minute {
		t.Errorf("recorded session = %q since %v", rec.SignInSession, rec.SignInStartedAt)
	}
	if res.Agent == nil || res.Agent.SignInSession != signInSession || res.Agent.AuthStatus != registry.AgentAuthLoggedOut {
		t.Errorf("result agent = %+v, want the recorded row", res.Agent)
	}
}

// A signed-in agent needs nothing opened.
func TestPrepareSignIn_SignedInOpensNothing(t *testing.T) {
	h := signInHarness(t)
	h.probes.setAuth("claude", claudeSignedIn)
	res := h.prepare(t, false)
	if res.Opened || res.Reused {
		t.Fatalf("result = %+v, want nothing opened", res)
	}
	if s := h.exec.sessionFor(signInSession); s != nil {
		t.Errorf("a sign-in session was opened for a signed-in agent: %+v", s)
	}
	if res.Agent.AuthStatus != registry.AgentAuthLoggedIn || res.Agent.AuthMethod != "claude.ai" || res.Agent.AuthPlan != "max" {
		t.Errorf("agent = %+v, want logged in via claude.ai on max", res.Agent)
	}
}

// A session already open is handed back, not replaced: a half-done login
// is never killed by a second caller. restart replaces it.
func TestPrepareSignIn_ReusesTheOpenSessionUnlessRestarted(t *testing.T) {
	h := signInHarness(t)
	h.prepare(t, false)
	first := h.exec.sessionFor(signInSession)

	res := h.prepare(t, false)
	if res.Opened || !res.Reused {
		t.Fatalf("second call = %+v, want the open session reused", res)
	}
	if h.exec.sessionFor(signInSession) != first || !first.alive {
		t.Error("the open session was replaced")
	}

	res = h.prepare(t, true)
	if !res.Opened || res.Reused {
		t.Fatalf("restart = %+v, want a fresh session", res)
	}
	if again := h.exec.sessionFor(signInSession); again == first || !again.alive {
		t.Error("restart didn't open a fresh session")
	}
}

// The login URL the CLI prints is read back from the pane and returned
// with the prepared session (LOOM-317), so it can be opened or copied
// without attaching; a session handed back has it too.
func TestPrepareSignIn_ReturnsTheLoginURL(t *testing.T) {
	const loginURL = "https://claude.ai/oauth/authorize?code=true&client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e" +
		"&response_type=code&scope=org%3Acreate_api_key+user%3Aprofile&redirect_uri=https%3A%2F%2Fconsole.anthropic.com%2Foauth%2Fcode%2Fcallback" +
		"&state=5f2c9b7e1d4a&code_challenge=Zx81kQm2vT0pR7sYw3nB6cF9hJ4dL5gA8eK1iM0oP&code_challenge_method=S256"
	h := signInHarness(t, router.WithSignInURLWait(2*time.Second))
	h.exec.capture = "Welcome to Claude Code\n\nOpen this URL in your browser: https://docs.claude.com/en/docs/claude-code\n" +
		loginURL + "\n\nPaste code here if prompted > "

	res := h.prepare(t, false)
	if !res.Opened {
		t.Fatalf("result = %+v, want a session opened", res)
	}
	// The OAuth URL, not the shorter documentation link above it.
	if res.LoginURL != loginURL {
		t.Errorf("login URL = %q, want the OAuth URL %q", res.LoginURL, loginURL)
	}

	// Handed back, the open session's URL is read again.
	if reused := h.prepare(t, false); !reused.Reused || reused.LoginURL != loginURL {
		t.Errorf("reused result = %+v, want the same URL", reused)
	}
}

// A URL the CLI is still printing isn't taken: the capture waits until
// two in a row read the same URL (LOOM-317 review).
func TestPrepareSignIn_WaitsForTheURLToStopChanging(t *testing.T) {
	const full = "https://claude.ai/oauth/authorize?code=true&client_id=abc&response_type=code&state=xyz&code_challenge=S256"
	h := signInHarness(t, router.WithSignInURLWait(3*time.Second))
	var mu sync.Mutex
	calls := 0
	h.exec.captureFunc = func() string {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return "Open this URL:\n" + full[:40] + "\n" // half printed
		}
		return "Open this URL:\n" + full + "\n"
	}
	res := h.prepare(t, false)
	if res.LoginURL != full {
		t.Errorf("login URL = %q, want the whole URL %q", res.LoginURL, full)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls < 3 {
		t.Errorf("%d captures, want the URL confirmed by a second identical one", calls)
	}
}

// A session a dispatch opened a moment ago may still be printing its URL
// when a sign-in call reuses it: the reuse waits for a stable URL too.
func TestPrepareSignIn_ReusedYoungSessionWaitsForTheURL(t *testing.T) {
	const full = "https://claude.ai/oauth/authorize?code=true&client_id=abc&response_type=code&state=xyz&code_challenge=S256"
	h := signInHarness(t, router.WithSignInURLWait(3*time.Second))
	h.exec.capture = full
	if res := h.prepare(t, false); !res.Opened {
		t.Fatalf("first prepare = %+v, want opened", res)
	}
	var mu sync.Mutex
	calls := 0
	h.exec.captureFunc = func() string {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return full[:len(full)-12] // still printing
		}
		return full
	}
	res := h.prepare(t, false)
	if !res.Reused || res.LoginURL != full {
		t.Errorf("reused result = %+v, want the whole URL", res)
	}
}

// The capture runs outside the lock, so the attempt can change under it:
// a restart records a new start, a close clears the session. The URL is
// then not returned with this attempt's metadata (LOOM-317 review).
func TestPrepareSignIn_URLDroppedWhenTheAttemptChangedDuringCapture(t *testing.T) {
	const full = "https://claude.ai/oauth/authorize?code=true&client_id=abc&response_type=code&state=xyz&code_challenge=S256"
	for _, tc := range []struct {
		name    string
		session string // what the other caller records meanwhile
	}{{"restarted", signInSession}, {"closed", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			h := signInHarness(t, router.WithSignInURLWait(3*time.Second))
			var once sync.Once
			h.exec.captureFunc = func() string {
				once.Do(func() {
					// Another caller's restart or close, recorded mid-capture.
					if err := h.store.SetAgentSignInSession(context.Background(), h.target.ID, "claude-code",
						tc.session, time.Now().UTC().Add(time.Minute)); err != nil {
						t.Errorf("SetAgentSignInSession: %v", err)
					}
				})
				return full
			}
			res := h.prepare(t, false)
			if !res.Opened {
				t.Fatalf("result = %+v, want opened", res)
			}
			if res.LoginURL != "" {
				t.Errorf("login URL = %q, want none: it belongs to another attempt", res.LoginURL)
			}
		})
	}
}

// The capture's wait runs outside the sign-in lock: a close queued on the
// same agent isn't held up behind it (LOOM-317 review).
func TestPrepareSignIn_CaptureDoesNotHoldTheLock(t *testing.T) {
	h := signInHarness(t, router.WithSignInURLWait(3*time.Second))
	started := make(chan struct{})
	var once sync.Once
	h.exec.captureFunc = func() string {
		once.Do(func() { close(started) })
		return "" // never a URL: the prepare waits its full 3s
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.r.PrepareSignIn(context.Background(), h.target.ID, "claude-code", false)
	}()
	<-started
	t0 := time.Now()
	if err := h.r.CloseSignIn(context.Background(), h.target.ID, "claude-code"); err != nil {
		t.Fatalf("CloseSignIn: %v", err)
	}
	if took := time.Since(t0); took > time.Second {
		t.Errorf("CloseSignIn waited %s behind the capture", took)
	}
	<-done
}

// The owner's rule for the capture (2026-11-29): the login URL is only
// returned, never stored or logged, and nothing else from the pane is
// kept. A device code and the URL sit in the pane as sentinels; after a
// sign-in, neither is in the logs (at any level), the agent's row, or any
// byte of the database files — nor when the capture fails with an error
// that carries pane text.
func TestPrepareSignIn_URLAndPaneNeverLoggedOrStored(t *testing.T) {
	const deviceCode = "SENTINEL-DEVICE-CODE-7Q4K"
	const loginURL = "https://claude.ai/oauth/authorize?code=true&client_id=abc&response_type=code&code_challenge=S256&state=SENTINEL-STATE-9X2Z"
	for _, tc := range []struct {
		name string
		fail bool
	}{{"captured", false}, {"capture fails", true}} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			h := signInHarness(t, router.WithSignInURLWait(500*time.Millisecond), router.WithLogger(logger))
			pane := "Use code " + deviceCode + " at\n" + loginURL + "\nPaste code here if prompted > "
			if tc.fail {
				h.exec.captureErr = errors.New("capture failed near: " + pane)
			} else {
				h.exec.capture = pane
			}
			res := h.prepare(t, false)
			if tc.fail && res.LoginURL != "" {
				t.Errorf("login URL = %q from a failed capture, want none", res.LoginURL)
			}
			if !tc.fail && res.LoginURL != loginURL {
				t.Errorf("login URL = %q, want %q", res.LoginURL, loginURL)
			}
			for _, s := range []string{deviceCode, "SENTINEL-STATE-9X2Z"} {
				if strings.Contains(logs.String(), s) {
					t.Errorf("logs carry %q:\n%s", s, logs.String())
				}
				if strings.Contains(res.LoginURL, deviceCode) {
					t.Errorf("login URL carries the device code")
				}
				row, err := h.store.GetTargetAgent(context.Background(), h.target.ID, "claude-code")
				if err != nil {
					t.Fatalf("GetTargetAgent: %v", err)
				}
				if dump := fmt.Sprintf("%+v", *row); strings.Contains(dump, s) {
					t.Errorf("the agent row stores %q: %s", s, dump)
				}
			}
			// Every file the test's store wrote (db, WAL, SHM) shares the
			// parent of this test's temp directories.
			root := filepath.Dir(t.TempDir())
			_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}
				b, rerr := os.ReadFile(p)
				if rerr != nil {
					return nil
				}
				for _, s := range []string{deviceCode, "SENTINEL-STATE-9X2Z"} {
					if bytes.Contains(b, []byte(s)) {
						t.Errorf("%s holds %q", p, s)
					}
				}
				return nil
			})
		})
	}
}

// A pane with no URL (the CLI hasn't printed it, or has already moved on)
// leaves the URL empty; the sign-in itself still opens.
func TestPrepareSignIn_NoURLLeavesItEmpty(t *testing.T) {
	h := signInHarness(t, router.WithSignInURLWait(30*time.Millisecond))
	h.exec.capture = "Welcome to Claude Code\n\nPaste code here if prompted > "
	res := h.prepare(t, false)
	if !res.Opened {
		t.Fatalf("result = %+v, want a session opened", res)
	}
	if res.LoginURL != "" {
		t.Errorf("login URL = %q, want none", res.LoginURL)
	}
}

// A recorded session that is gone (the person exited its shell, the
// orphan sweep took it) is opened again.
func TestPrepareSignIn_ReopensASessionThatIsGone(t *testing.T) {
	h := signInHarness(t)
	h.prepare(t, false)
	if err := h.exec.KillSession(context.Background(), signInSession); err != nil {
		t.Fatal(err)
	}
	if res := h.prepare(t, false); !res.Opened {
		t.Fatalf("result = %+v, want it opened again", res)
	}
	if s := h.exec.sessionFor(signInSession); s == nil || !s.alive {
		t.Error("no live sign-in session")
	}
}

func TestPrepareSignIn_Refusals(t *testing.T) {
	h := signInHarness(t)
	ctx := context.Background()
	if _, err := h.r.PrepareSignIn(ctx, h.target.ID, "nope", false); !errors.Is(err, router.ErrUnknownAgentType) {
		t.Errorf("unknown agent type: err = %v, want ErrUnknownAgentType", err)
	}
	if _, err := h.r.PrepareSignIn(ctx, h.target.ID, "codex", false); !errors.Is(err, router.ErrNoSignIn) {
		t.Errorf("agent type without a sign-in: err = %v, want ErrNoSignIn", err)
	}
	if _, err := h.r.PrepareSignIn(ctx, uuid.NewString(), "claude-code", false); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("unknown target: err = %v, want ErrNotFound", err)
	}
	h.probes.mu.Lock()
	h.probes.installed["claude"] = false
	h.probes.mu.Unlock()
	var unavailable *router.AgentUnavailableError
	if _, err := h.r.PrepareSignIn(ctx, h.target.ID, "claude-code", false); !errors.As(err, &unavailable) {
		t.Errorf("not installed: err = %v, want AgentUnavailableError", err)
	}
	if s := h.exec.sessionFor(signInSession); s != nil {
		t.Errorf("a refused sign-in opened a session: %+v", s)
	}
}

// LOOM-316: a probe that finds the agent signed in after it was signed
// out closes the sign-in session: the person is done.
func TestProbe_SignedInClosesTheSignInSession(t *testing.T) {
	h := signInHarness(t)
	h.prepare(t, false)
	h.probes.setAuth("claude", claudeSignedIn)
	if _, err := h.r.RefreshTargetAgents(context.Background(), h.target.ID); err != nil {
		t.Fatalf("RefreshTargetAgents: %v", err)
	}
	if s := h.exec.sessionFor(signInSession); s == nil || s.alive {
		t.Error("the sign-in session is still open after the agent signed in")
	}
	rec := h.agentRecord(t, "claude-code")
	if rec.SignInSession != "" || rec.SignInStartedAt != nil || rec.AuthStatus != registry.AgentAuthLoggedIn {
		t.Errorf("record = %+v, want signed in with no session", rec)
	}
}

// While still signed out, a probe leaves the session to the person.
func TestProbe_SignedOutKeepsTheSignInSession(t *testing.T) {
	h := signInHarness(t)
	h.prepare(t, false)
	if _, err := h.r.RefreshTargetAgents(context.Background(), h.target.ID); err != nil {
		t.Fatalf("RefreshTargetAgents: %v", err)
	}
	if s := h.exec.sessionFor(signInSession); s == nil || !s.alive {
		t.Error("a probe closed the sign-in session of a still signed-out agent")
	}
}

func TestCloseSignIn(t *testing.T) {
	h := signInHarness(t)
	ctx := context.Background()
	if err := h.r.CloseSignIn(ctx, h.target.ID, "claude-code"); err != nil {
		t.Fatalf("CloseSignIn with nothing open: %v", err)
	}
	h.prepare(t, false)
	if err := h.r.CloseSignIn(ctx, h.target.ID, "claude-code"); err != nil {
		t.Fatalf("CloseSignIn: %v", err)
	}
	if s := h.exec.sessionFor(signInSession); s == nil || s.alive {
		t.Error("the sign-in session is still open")
	}
	if rec := h.agentRecord(t, "claude-code"); rec.SignInSession != "" {
		t.Errorf("record still names %q", rec.SignInSession)
	}
	if err := h.r.CloseSignIn(ctx, h.target.ID, "nope"); !errors.Is(err, router.ErrUnknownAgentType) {
		t.Errorf("unknown agent type: err = %v, want ErrUnknownAgentType", err)
	}
}

// The method and plan are kept only as short words: anything else an
// adapter's parser lets through (an email, a sentence) is dropped.
func TestProbe_AuthDetailsAreShortWordsOnly(t *testing.T) {
	h := signInHarness(t)
	cases := []struct{ out, method, plan string }{
		{`{"loggedIn": true, "authMethod": "Claude.AI", "subscriptionType": "max"}`, "claude.ai", "max"},
		{`{"loggedIn": true, "authMethod": "someone@example.com", "subscriptionType": "Max plan for someone"}`, "", ""},
		{`{"loggedIn": true, "authMethod": "` + strings.Repeat("a", 40) + `"}`, "", ""},
	}
	for _, tc := range cases {
		h.probes.setAuth("claude", tc.out)
		if _, err := h.r.RefreshTargetAgents(context.Background(), h.target.ID); err != nil {
			t.Fatalf("RefreshTargetAgents: %v", err)
		}
		rec := h.agentRecord(t, "claude-code")
		if rec.AuthMethod != tc.method || rec.AuthPlan != tc.plan {
			t.Errorf("auth output %s: method %q plan %q, want %q %q", tc.out, rec.AuthMethod, rec.AuthPlan, tc.method, tc.plan)
		}
	}
}

// LOOM-316, the dispatch gate: the probe right before a launch says the
// agent is signed out, so instead of an agent that can only stop at its
// sign-in screen, the dispatch fails at once with login_required naming
// the sign-in session to attach to. No agent task is launched.
func TestDispatch_SignedOutAgentOpensItsSignInInsteadOfLaunching(t *testing.T) {
	h := signInHarness(t)
	h.decide(h.provisionDecision("claude-code"))
	_, err := h.r.Dispatch(context.Background(), "conv-1", "run hostname on host-a")
	if err == nil {
		t.Fatal("Dispatch: nil error for a signed-out agent")
	}
	if got := router.ClassifyError(err); got != registry.ErrorClassLoginRequired {
		t.Errorf("ClassifyError = %q, want login_required", got)
	}
	for _, want := range []string{"isn't signed in", "host-a", "tmux -L loomux attach -t " + signInSession, "ANTHROPIC_API_KEY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
	tasks, _ := h.store.ListTasks(context.Background())
	for _, task := range tasks {
		if task.Kind == registry.TaskKindAgent {
			t.Errorf("an agent task was launched: %+v", task)
		}
	}
	if s := h.exec.sessionFor(signInSession); s == nil || !s.alive {
		t.Error("no sign-in session opened")
	}
}

// An API key for the agent in the vault signs it in without a login: the
// gate steps aside and the agent launches.
func TestDispatch_VaultKeyBypassesTheSignInGate(t *testing.T) {
	h := signInHarness(t)
	if err := h.store.CreateCredential(context.Background(), &registry.Credential{
		ID: uuid.NewString(), Name: "ANTHROPIC_API_KEY", AgentType: "claude-code", Value: "sk-ant-test-0000000000",
	}); err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}
	h.decide(h.provisionDecision("claude-code"))
	if _, err := h.r.Dispatch(context.Background(), "conv-1", "run hostname on host-a"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if s := h.exec.sessionFor(signInSession); s != nil {
		t.Errorf("a sign-in session was opened despite the vault key: %+v", s)
	}
	launched := false
	tasks, _ := h.store.ListTasks(context.Background())
	for _, task := range tasks {
		launched = launched || task.Kind == registry.TaskKindAgent
	}
	if !launched {
		t.Error("the agent wasn't launched")
	}
}

// A credential for something else (a GitHub token) is no sign-in.
func TestDispatch_OtherVaultCredentialsDontBypassTheGate(t *testing.T) {
	h := signInHarness(t)
	if err := h.store.CreateCredential(context.Background(), &registry.Credential{
		ID: uuid.NewString(), Name: "GITHUB_TOKEN", Value: "ghp-test-000000000000",
	}); err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}
	h.decide(h.provisionDecision("claude-code"))
	_, err := h.r.Dispatch(context.Background(), "conv-1", "run hostname on host-a")
	if got := router.ClassifyError(err); got != registry.ErrorClassLoginRequired {
		t.Fatalf("ClassifyError = %q (err %v), want login_required", got, err)
	}
}

// signedInAttentionHarness: the attention harness's claude-code made a
// probed CLI with a sign-in, signed in as far as its own check says.
func signedInAttentionHarness(t *testing.T) (registry.Store, *fakeExecutor, *router.Router, *registry.Workspace, *probeScript) {
	t.Helper()
	probes := &probeScript{installed: map[string]bool{"claude": true}, auth: map[string]string{"claude": claudeSignedIn}}
	store, exec, r, ws := attentionHarnessWith(t, func(exec *fakeExecutor, types router.AgentTypeRegistry) {
		exec.runOnce = probes.runOnce
		at := types["claude-code"]
		at.Binary = "claude"
		at.AuthCheck = &router.AuthCheck{Args: []string{"auth", "status"},
			LoggedIn: regexp.MustCompile(`"loggedIn":\s*true`), LoggedOut: regexp.MustCompile(`"loggedIn":\s*false`)}
		types["claude-code"] = at
		withSignIn(types)
	})
	return store, exec, r, ws, probes
}

func agentRow(t *testing.T, store registry.Store, ws *registry.Workspace) *registry.TargetAgent {
	t.Helper()
	rec, err := store.GetTargetAgent(context.Background(), ws.TargetID, "claude-code")
	if err != nil {
		t.Fatalf("GetTargetAgent: %v", err)
	}
	return rec
}

// LOOM-316: a turn that still reaches a sign-in screen (the CLI's own
// check said signed in) records what it saw, opens the sign-in session
// and names it first; the task's own pane is kept as before.
func TestDispatch_SignInScreenRecordsTheProblemAndOpensASignIn(t *testing.T) {
	store, exec, r, ws, _ := signedInAttentionHarness(t)
	exec.capture = "LOGIN"
	_, err := r.Dispatch(context.Background(), "conv-1", "hello")
	if got := router.ClassifyError(err); got != registry.ErrorClassLoginRequired {
		t.Fatalf("ClassifyError = %q (err %v), want login_required", got, err)
	}
	task := onlyTask(t, store, ws.ID)
	msg := err.Error()
	signIn := strings.Index(msg, "tmux -L loomux attach -t "+signInSession)
	pane := strings.Index(msg, "tmux -L loomux attach -t "+task.TmuxSession)
	if signIn < 0 || pane < 0 || signIn > pane {
		t.Errorf("error should name the sign-in session first, then the task's pane: %v", err)
	}
	if s := exec.sessionFor(signInSession); s == nil || !s.alive {
		t.Error("no sign-in session opened")
	}
	if alive, _ := exec.HasSession(context.Background(), task.TmuxSession); !alive {
		t.Error("the task's pane was torn down")
	}
	rec := agentRow(t, store, ws)
	if rec.SignInProblem != registry.AgentSignInSignedOut || rec.SignInProblemAt == nil {
		t.Errorf("sign-in problem = %q at %v, want signed_out recorded", rec.SignInProblem, rec.SignInProblemAt)
	}

	// The person signs in; the next turn finishes normally, which proves
	// it: the problem is cleared and the sign-in session closed.
	exec.set(func() {
		exec.capture = "all done"
		exec.fileExists = true
	})
	if _, err := r.Dispatch(context.Background(), "conv-2", "hello again"); err != nil {
		t.Fatalf("second Dispatch: %v", err)
	}
	rec = agentRow(t, store, ws)
	if rec.SignInProblem != "" || rec.SignInSession != "" {
		t.Errorf("after a finished turn: problem %q, session %q; want both cleared", rec.SignInProblem, rec.SignInSession)
	}
	if s := exec.sessionFor(signInSession); s == nil || s.alive {
		t.Error("the sign-in session is still open after a finished turn")
	}
}

// LOOM-316: a usage limit is recorded against the agent on that target
// until a later turn there finishes normally.
func TestDispatch_UsageLimitIsRecordedUntilATurnFinishes(t *testing.T) {
	store, exec, r, ws, _ := signedInAttentionHarness(t)
	exec.set(func() {
		exec.capture = "LIMIT"
		exec.fileExists = true
	})
	if _, err := r.Dispatch(context.Background(), "conv-1", "hello"); router.ClassifyError(err) != registry.ErrorClassAgentRateLimited {
		t.Fatalf("Dispatch: err %v, want agent_rate_limited", err)
	}
	rec := agentRow(t, store, ws)
	if rec.LimitedAt == nil || rec.LimitResets != "5pm (Europe/Berlin)" {
		t.Fatalf("rate limit = %v %q, want it recorded with its reset", rec.LimitedAt, rec.LimitResets)
	}

	exec.set(func() { exec.capture = "all done" })
	if _, err := r.Dispatch(context.Background(), "conv-2", "hello again"); err != nil {
		t.Fatalf("second Dispatch: %v", err)
	}
	if rec = agentRow(t, store, ws); rec.LimitedAt != nil || rec.LimitResets != "" {
		t.Errorf("rate limit = %v %q after a finished turn, want cleared", rec.LimitedAt, rec.LimitResets)
	}
}

func TestSignInProblemFor(t *testing.T) {
	cases := map[string]string{
		"OAuth token has expired. Please obtain a new token or refresh your existing token.": registry.AgentSignInExpired,
		"Invalid API key · Please run /login":                                                registry.AgentSignInInvalid,
		"Select login method:":                                                               registry.AgentSignInSignedOut,
		"Sign in with ChatGPT":                                                               registry.AgentSignInSignedOut,
		"Please run /login":                                                                  registry.AgentSignInSignedOut,
	}
	for detail, want := range cases {
		if got := router.SignInProblemFor(detail); got != want {
			t.Errorf("SignInProblemFor(%q) = %q, want %q", detail, got, want)
		}
	}
}

// An agent no vault credential signs in (Codex) is gated whatever the
// vault holds, and its error offers no credential to store.
func TestDispatch_SignInGateForAnAgentNoKeySignsIn(t *testing.T) {
	h := newAvailabilityHarnessOpts(t, func(types router.AgentTypeRegistry) {
		withSignIn(types)
		at := types["claude-code"]
		at.SignIn = &router.SignIn{Args: []string{"login", "--device-auth"}}
		types["claude-code"] = at
	})
	h.probes.install("claude")
	h.probes.setAuth("claude", claudeSignedOut)
	if err := h.store.CreateCredential(context.Background(), &registry.Credential{
		ID: uuid.NewString(), Name: "OPENAI_API_KEY", AgentType: "claude-code", Value: "sk-test-000000000000",
	}); err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}
	h.decide(h.provisionDecision("claude-code"))
	_, err := h.r.Dispatch(context.Background(), "conv-1", "run hostname on host-a")
	if got := router.ClassifyError(err); got != registry.ErrorClassLoginRequired {
		t.Fatalf("ClassifyError = %q (err %v), want login_required", got, err)
	}
	if strings.Contains(err.Error(), "credential") {
		t.Errorf("error offers a credential that wouldn't sign the agent in: %v", err)
	}
}

// A sign-in restarted while a turn runs is the person's new attempt: the
// turn finishing doesn't close it (LOOM-316, codex review).
func TestDispatch_TurnKeepsASignInRestartedDuringIt(t *testing.T) {
	store, exec, r, ws, _ := signedInAttentionHarness(t)
	exec.set(func() {
		exec.capture = "all done"
		exec.fileExists = true
		exec.onWaiting = func() {
			if _, err := r.PrepareSignIn(context.Background(), ws.TargetID, "claude-code", true); err != nil {
				t.Errorf("PrepareSignIn: %v", err)
			}
		}
	})
	if _, err := r.Dispatch(context.Background(), "conv-1", "hello"); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if rec := agentRow(t, store, ws); rec.SignInSession != signInSession {
		t.Errorf("sign-in session = %q after the turn, want the one restarted during it kept", rec.SignInSession)
	}
	if s := exec.sessionFor(signInSession); s == nil || !s.alive {
		t.Error("the sign-in restarted during the turn was closed")
	}
}

// A sign-in session nearly as old as the orphan sweep's limit, or one
// Loomux has no record of, is replaced rather than handed back: the sweep
// would take it, or the API wouldn't report it (codex review).
func TestPrepareSignIn_ReplacesAnOldOrUnrecordedSession(t *testing.T) {
	h := signInHarness(t)
	ctx := context.Background()
	h.prepare(t, false)
	old := h.exec.sessionFor(signInSession)
	if err := h.store.SetAgentSignInSession(ctx, h.target.ID, "claude-code", signInSession,
		time.Now().Add(-registry.SignInSessionTTL+time.Hour)); err != nil {
		t.Fatal(err)
	}
	res := h.prepare(t, false)
	if !res.Opened || res.Reused {
		t.Fatalf("result = %+v, want the old session replaced", res)
	}
	if fresh := h.exec.sessionFor(signInSession); fresh == old || !fresh.alive || old.alive {
		t.Error("the old session wasn't replaced by a fresh one")
	}
	if rec := h.agentRecord(t, "claude-code"); rec.SignInStartedAt == nil || time.Since(*rec.SignInStartedAt) > time.Minute {
		t.Errorf("recorded start = %v, want now", rec.SignInStartedAt)
	}

	// Recorded nowhere (the record was cleared), still running.
	if err := h.store.SetAgentSignInSession(ctx, h.target.ID, "claude-code", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	stray := h.exec.sessionFor(signInSession)
	if res := h.prepare(t, false); !res.Opened {
		t.Fatalf("result = %+v, want the unrecorded session replaced", res)
	}
	if stray.alive {
		t.Error("the unrecorded session is still running")
	}
}
