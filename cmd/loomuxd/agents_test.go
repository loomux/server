package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAgentAPI answers the routes `loomuxd agents` uses (LOOM-316) with
// two targets: host-a, whose claude-code is signed out with a sign-in
// open, and workhost, whose codex is signed in.
type fakeAgentAPI struct {
	mu       sync.Mutex
	requests []string
	bodies   []string
	// hostAProbe is what POST /targets/t-host-a/probe answers; empty is the
	// agent signed in (LOOM-317's wait). Read per request, so a test can
	// set it before or during the run.
	hostAProbe string
	// hostASignIn, when set, is the agent the claude-code sign-in call on
	// host-a answers with (its state when the sign-in opened).
	hostASignIn string
	// probeDelay holds each host-a probe this long (or until the client
	// gives up): a stalled target.
	probeDelay time.Duration
}

const (
	hostASignIn = `"sign_in":{` +
		`"tmux_session":"loomux-signin-claude-code","started_at":"2026-11-20T10:00:00Z",` +
		`"attach_command":"tmux -L loomux attach -t loomux-signin-claude-code",` +
		`"capture_command":"tmux -L loomux capture-pane -p -J -S - -t loomux-signin-claude-code",` +
		`"attach_commands":[{"via":"ssh","command":"ssh dev@host-a -t 'tmux -L loomux attach -t loomux-signin-claude-code'"}]}`
	hostAClaudeOpen = `{"agent_type":"claude-code","available":true,"version":"2.1.329","auth_status":"logged_out",` +
		`"checked_at":"2026-11-20T10:00:00Z","auth":{"state":"logged_out","method":"none",` + hostASignIn + `}}`
	// The call that opened it also carries the login URL (LOOM-317).
	hostAClaudeOpened = `{"agent_type":"claude-code","available":true,"version":"2.1.329","auth_status":"logged_out",` +
		`"checked_at":"2026-11-20T10:00:00Z","auth":{"state":"logged_out","method":"none",` +
		`"sign_in":{` +
		`"tmux_session":"loomux-signin-claude-code","started_at":"2026-11-20T10:00:00Z",` +
		`"attach_command":"tmux -L loomux attach -t loomux-signin-claude-code",` +
		`"capture_command":"tmux -L loomux capture-pane -p -J -S - -t loomux-signin-claude-code",` +
		`"login_url":"https://claude.ai/oauth/authorize?code=true&state=abc",` +
		`"attach_commands":[{"via":"ssh","command":"ssh dev@host-a -t 'tmux -L loomux attach -t loomux-signin-claude-code'"}]}}}`
)

func (f *fakeAgentAPI) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	record := func(r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, string(b))
		f.mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("%s %s: Authorization = %q", r.Method, r.URL.Path, got)
		}
	}
	reply := func(w http.ResponseWriter, status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	mux.HandleFunc("GET /api/v1/targets", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, 200, `{"targets":[{"id":"t-host-a","name":"host-a"},{"id":"t-workhost","name":"workhost"}]}`)
	})
	mux.HandleFunc("GET /api/v1/targets/t-host-a/agents", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, 200, `{"agents":[`+hostAClaudeOpen+`,{"agent_type":"codex","available":false,"checked_at":"2026-11-20T10:00:00Z"}]}`)
	})
	mux.HandleFunc("GET /api/v1/targets/t-workhost/agents", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, 200, `{"agents":[{"agent_type":"codex","available":true,"auth_status":"logged_in","checked_at":"2026-11-20T09:00:00Z",`+
			`"auth":{"state":"logged_in","method":"chatgpt"}}]}`)
	})
	mux.HandleFunc("POST /api/v1/targets/t-workhost/probe", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, 200, `{"health":{"reachable":true},"agents":[{"agent_type":"codex","available":true,"auth_status":"logged_in",`+
			`"checked_at":"2026-11-20T11:00:00Z","auth":{"state":"rate_limited","method":"chatgpt","rate_limit":`+
			`{"observed_at":"2026-11-20T10:30:00Z","resets":"in 2 hours"}}}]}`)
	})
	mux.HandleFunc("POST /api/v1/targets/t-host-a/probe", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		f.mu.Lock()
		body, delay := f.hostAProbe, f.probeDelay
		f.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		if body == "" {
			body = `{"health":{"reachable":true},"agents":[{"agent_type":"claude-code","available":true,"auth_status":"logged_in",` +
				`"checked_at":"2026-11-20T11:00:00Z","auth":{"state":"logged_in","method":"claude.ai"}}]}`
		}
		reply(w, 200, body)
	})
	mux.HandleFunc("POST /api/v1/targets/t-host-a/agents/claude-code/sign-in", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		f.mu.Lock()
		agent := f.hostASignIn
		f.mu.Unlock()
		if agent == "" {
			agent = hostAClaudeOpened
		}
		reply(w, 200, `{"agent":`+agent+`,"opened":true,"reused":false}`)
	})
	mux.HandleFunc("POST /api/v1/targets/t-workhost/agents/codex/sign-in", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, 200, `{"agent":{"agent_type":"codex","available":true,"auth_status":"logged_in",`+
			`"auth":{"state":"logged_in","method":"chatgpt"}},"opened":false,"reused":false}`)
	})
	mux.HandleFunc("POST /api/v1/targets/t-host-a/agents/codex/sign-in", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		reply(w, 409, `{"error":"the agent's CLI isn't installed on this target","code":"agent_unavailable"}`)
	})
	mux.HandleFunc("DELETE /api/v1/targets/t-host-a/agents/claude-code/sign-in", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func runAgentsAgainst(t *testing.T, args ...string) (stdout, stderr string, code int, api *fakeAgentAPI) {
	t.Helper()
	return runAgentsWith(t, &fakeAgentAPI{}, args...)
}

func runAgentsWith(t *testing.T, api *fakeAgentAPI, args ...string) (stdout, stderr string, code int, got *fakeAgentAPI) {
	t.Helper()
	srv := httptest.NewServer(api.handler(t))
	t.Cleanup(srv.Close)
	env := map[string]string{"LOOMUX_URL": srv.URL + "/", "LOOMUX_TOKEN": "tok"}
	var out, errOut bytes.Buffer
	code = runAgents(args, func(k string) string { return env[k] }, &out, &errOut)
	return out.String(), errOut.String(), code, api
}

func TestAgentsStatus(t *testing.T) {
	out, errOut, code, _ := runAgentsAgainst(t, "status")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	for _, want := range []string{
		"TARGET", "AGENT", "STATE",
		"host-a", "claude-code", "logged_out",
		"not installed",
		"workhost", "codex", "logged_in", "chatgpt",
		"ssh dev@host-a -t 'tmux -L loomux attach -t loomux-signin-claude-code'",
		// LOOM-317: how to read the pane again, and the hidden paste.
		"tmux -L loomux capture-pane -p -J -S - -t loomux-signin-claude-code",
		"The code won't echo as you type it: paste it once, then press Enter.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}
}

func TestAgentsStatus_OneTargetRefreshed(t *testing.T) {
	out, errOut, code, api := runAgentsAgainst(t, "status", "-target", "workhost", "-refresh")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	if strings.Contains(out, "host-a") {
		t.Errorf("-target workhost listed host-a:\n%s", out)
	}
	for _, want := range []string{"rate_limited", "resets in 2 hours"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	want := []string{"GET /api/v1/targets", "POST /api/v1/targets/t-workhost/probe"}
	if strings.Join(api.requests, ",") != strings.Join(want, ",") {
		t.Errorf("requests = %q, want %q", api.requests, want)
	}
}

func TestAgentsSignIn_Opened(t *testing.T) {
	out, errOut, code, api := runAgentsAgainst(t, "sign-in", "-target", "host-a", "-agent", "claude-code", "-restart", "-wait", "0")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	for _, want := range []string{"claude-code", "host-a", "ssh dev@host-a -t 'tmux -L loomux attach -t loomux-signin-claude-code'",
		"tmux -L loomux attach -t loomux-signin-claude-code",
		// LOOM-317: the URL outside tmux, the capture hint, the paste note.
		"https://claude.ai/oauth/authorize?code=true&state=abc",
		"tmux -L loomux capture-pane -p -J -S - -t loomux-signin-claude-code",
		"The code won't echo as you type it: paste it once, then press Enter."} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	var body struct {
		Restart bool `json:"restart"`
	}
	if err := json.Unmarshal([]byte(api.bodies[len(api.bodies)-1]), &body); err != nil || !body.Restart {
		t.Errorf("request body = %q, want restart true", api.bodies[len(api.bodies)-1])
	}
}

// LOOM-317: after opening the sign-in, `sign-in -wait` re-probes and
// reports the state change the person can't see in the hidden code
// input.
func TestAgentsSignIn_WaitsForSignedIn(t *testing.T) {
	old := agentsSignInPoll
	agentsSignInPoll = time.Millisecond
	t.Cleanup(func() { agentsSignInPoll = old })
	out, errOut, code, api := runAgentsAgainst(t, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "100ms")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	if !strings.Contains(out, "Signed in") || !strings.Contains(out, "logged_in") {
		t.Errorf("output = %q, want it to report the agent signed in", out)
	}
	probes := 0
	for _, r := range api.requests {
		if r == "POST /api/v1/targets/t-host-a/probe" {
			probes++
		}
	}
	if probes == 0 {
		t.Errorf("requests = %q, want a probe while waiting", api.requests)
	}
}

// Still signed out when the wait runs out: a report, not an error.
func TestAgentsSignIn_StillWaiting(t *testing.T) {
	old := agentsSignInPoll
	agentsSignInPoll = time.Millisecond
	t.Cleanup(func() { agentsSignInPoll = old })
	api := &fakeAgentAPI{hostAProbe: `{"health":{"reachable":true},"agents":[` + hostAClaudeOpen + `]}`}
	out, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "20ms")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	if !strings.Contains(out, "Still waiting") || !strings.Contains(out, "logged_out") {
		t.Errorf("output = %q, want it to report the state still waiting", out)
	}
}

// A problem the agent reports after the paste is a failure, said so.
func TestAgentsSignIn_Failed(t *testing.T) {
	old := agentsSignInPoll
	agentsSignInPoll = time.Millisecond
	t.Cleanup(func() { agentsSignInPoll = old })
	api := &fakeAgentAPI{hostAProbe: `{"health":{"reachable":true},"agents":[{"agent_type":"claude-code","available":true,` +
		`"auth_status":"logged_out","auth":{"state":"logged_out","problem":{"kind":"invalid_credentials",` +
		`"observed_at":"2026-11-20T11:00:00Z"},` + hostASignIn + `}}]}`}
	_, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "100ms")
	if code == 0 || !strings.Contains(errOut, "failed") || !strings.Contains(errOut, "invalid_credentials") {
		t.Errorf("exit %d, stderr %q; want a failed sign-in report", code, errOut)
	}
}

// fastPoll makes the wait loop poll every millisecond for one test.
func fastPoll(t *testing.T) {
	old := agentsSignInPoll
	agentsSignInPoll = time.Millisecond
	t.Cleanup(func() { agentsSignInPoll = old })
}

// claudeWith is host-a's claude-code entry with the given auth state and
// optional problem JSON, its sign-in session open.
func claudeWith(state, problem string) string {
	p := ""
	if problem != "" {
		p = `"problem":` + problem + `,`
	}
	return `{"agent_type":"claude-code","available":true,"auth_status":"logged_out","checked_at":"2026-11-20T10:00:00Z",` +
		`"auth":{"state":"` + state + `","method":"none",` + p + hostASignIn + `}}`
}

// LOOM-317 review: the problem that was the reason for signing in (seen
// before the sign-in opened) isn't a new failure; the wait goes on.
func TestAgentsSignIn_TheProblemItOpenedForIsNotAFailure(t *testing.T) {
	fastPoll(t)
	old := `{"kind":"expired","observed_at":"2026-11-20T09:00:00Z"}`
	api := &fakeAgentAPI{hostASignIn: claudeWith("expired", old),
		hostAProbe: `{"health":{"reachable":true},"agents":[` + claudeWith("expired", old) + `]}`}
	out, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "30ms")
	if code != 0 || !strings.Contains(out, "Still waiting") {
		t.Errorf("exit %d, stdout %q, stderr %q; want still waiting, not a failure", code, out, errOut)
	}
}

// The same kind seen again after the sign-in opened is a new failure.
func TestAgentsSignIn_TheProblemSeenAgainIsAFailure(t *testing.T) {
	fastPoll(t)
	api := &fakeAgentAPI{hostASignIn: claudeWith("expired", `{"kind":"expired","observed_at":"2026-11-20T09:00:00Z"}`),
		hostAProbe: `{"health":{"reachable":true},"agents":[` +
			claudeWith("expired", `{"kind":"expired","observed_at":"2026-11-20T10:05:00Z"}`) + `]}`}
	_, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "100ms")
	if code == 0 || !strings.Contains(errOut, "failed") {
		t.Errorf("exit %d, stderr %q; want a failed sign-in", code, errOut)
	}
}

// An agent already expired when the sign-in opened isn't a failure for
// still being expired.
func TestAgentsSignIn_AlreadyExpiredIsNotAFailure(t *testing.T) {
	fastPoll(t)
	api := &fakeAgentAPI{hostASignIn: claudeWith("expired", ""),
		hostAProbe: `{"health":{"reachable":true},"agents":[` + claudeWith("expired", "") + `]}`}
	out, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "30ms")
	if code != 0 || !strings.Contains(out, "Still waiting") {
		t.Errorf("exit %d, stdout %q, stderr %q; want still waiting", code, out, errOut)
	}
}

// The CLI saying logged in while the API derives the sign-in expired (an
// expiry already past) is not a success: it reports the expiry.
func TestAgentsSignIn_LoggedInButExpiredIsNotSignedIn(t *testing.T) {
	fastPoll(t)
	expiredButLoggedIn := `{"agent_type":"claude-code","available":true,"auth_status":"logged_in","checked_at":"2026-11-20T10:05:00Z",` +
		`"auth":{"state":"expired","method":"claude.ai","expires_at":"2026-11-20T09:00:00Z"}}`
	api := &fakeAgentAPI{hostAProbe: `{"health":{"reachable":true},"agents":[` + expiredButLoggedIn + `]}`}
	out, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "100ms")
	if strings.Contains(out, "Signed in:") {
		t.Errorf("output = %q, want no success for an expired sign-in", out)
	}
	if code == 0 || !strings.Contains(errOut, "expired") {
		t.Errorf("exit %d, stderr %q; want the expiry reported", code, errOut)
	}
}

// A usage limit recorded before the sign-in outranks logged_in in the
// derived state, but a CLI saying logged_in then is signed in: that's a
// success, not "closed while still rate_limited".
func TestAgentsSignIn_RateLimitedButLoggedInIsSignedIn(t *testing.T) {
	fastPoll(t)
	api := &fakeAgentAPI{hostAProbe: `{"health":{"reachable":true},"agents":[{"agent_type":"claude-code","available":true,` +
		`"auth_status":"logged_in","checked_at":"2026-11-20T10:05:00Z","auth":{"state":"rate_limited","method":"claude.ai",` +
		`"rate_limit":{"observed_at":"2026-11-20T09:00:00Z","resets":"in 2 hours"}}}]}`}
	out, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "100ms")
	if code != 0 || !strings.Contains(out, "Signed in:") {
		t.Errorf("exit %d, stdout %q, stderr %q; want signed in", code, out, errOut)
	}
}

// -restart of an agent signed in but rate limited is "already signed in".
func TestAgentsSignIn_RestartWhileRateLimitedIsAlreadySignedIn(t *testing.T) {
	fastPoll(t)
	api := &fakeAgentAPI{hostASignIn: `{"agent_type":"claude-code","available":true,"auth_status":"logged_in",` +
		`"checked_at":"2026-11-20T10:00:00Z","auth":{"state":"rate_limited","method":"claude.ai",` +
		`"rate_limit":{"observed_at":"2026-11-20T09:00:00Z","resets":"in 2 hours"},` + hostASignIn + `}}`}
	out, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-restart", "-wait", "100ms")
	if code != 0 || !strings.Contains(out, "was already signed in") {
		t.Errorf("exit %d, stdout %q, stderr %q; want the already-signed-in note", code, out, errOut)
	}
}

// -restart while signed in (another account): the old login still says
// logged_in, so the CLI doesn't claim the new one finished.
func TestAgentsSignIn_RestartWhileSignedInDoesNotClaimSuccess(t *testing.T) {
	fastPoll(t)
	api := &fakeAgentAPI{hostASignIn: `{"agent_type":"claude-code","available":true,"auth_status":"logged_in",` +
		`"checked_at":"2026-11-20T10:00:00Z","auth":{"state":"logged_in","method":"claude.ai",` + hostASignIn + `}}`}
	out, errOut, code, got := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-restart", "-wait", "100ms")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	if strings.Contains(out, "Signed in:") || !strings.Contains(out, "was already signed in") {
		t.Errorf("output = %q, want no success claim and the already-signed-in note", out)
	}
	for _, r := range got.requests {
		if r == "POST /api/v1/targets/t-host-a/probe" {
			t.Errorf("probed while there's nothing it could tell: %q", got.requests)
		}
	}
}

// The wait is a deadline: a short one doesn't sleep a whole poll, and a
// stalled probe is cut off at it rather than at the client's 2 minutes.
func TestAgentsSignIn_WaitIsADeadline(t *testing.T) {
	start := time.Now()
	api := &fakeAgentAPI{hostAProbe: `{"health":{"reachable":true},"agents":[` + hostAClaudeOpen + `]}`}
	if _, errOut, code, _ := runAgentsWith(t, api, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "50ms"); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a 50ms wait took %s (the 5s poll wasn't bounded)", took)
	}

	fastPoll(t)
	start = time.Now()
	stalled := &fakeAgentAPI{probeDelay: time.Minute}
	out, errOut, code, _ := runAgentsWith(t, stalled, "sign-in", "-target", "host-a", "-agent", "claude-code", "-wait", "200ms")
	if code != 0 || !strings.Contains(out, "Still waiting") {
		t.Errorf("exit %d, stdout %q, stderr %q; want still waiting", code, out, errOut)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a 200ms wait with a stalled probe took %s", took)
	}
}

func TestAgentsSignIn_AlreadySignedIn(t *testing.T) {
	out, _, code, _ := runAgentsAgainst(t, "sign-in", "-target", "t-workhost", "-agent", "codex")
	if code != 0 || !strings.Contains(out, "already signed in") {
		t.Errorf("exit %d, output %q; want it to say codex is already signed in", code, out)
	}
}

func TestAgentsSignIn_APIError(t *testing.T) {
	_, errOut, code, _ := runAgentsAgainst(t, "sign-in", "-target", "host-a", "-agent", "codex")
	if code == 0 || !strings.Contains(errOut, "isn't installed") || !strings.Contains(errOut, "agent_unavailable") {
		t.Errorf("exit %d, stderr %q; want the API's error", code, errOut)
	}
}

func TestAgentsSignIn_Close(t *testing.T) {
	out, errOut, code, api := runAgentsAgainst(t, "sign-in", "-close", "-target", "host-a", "-agent", "claude-code")
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errOut)
	}
	if api.requests[len(api.requests)-1] != "DELETE /api/v1/targets/t-host-a/agents/claude-code/sign-in" || !strings.Contains(out, "closed") {
		t.Errorf("requests %q, output %q", api.requests, out)
	}
}

func TestAgents_Usage(t *testing.T) {
	cases := [][]string{
		{},
		{"nope"},
		{"sign-in", "-target", "host-a"},
		{"sign-in", "-agent", "codex"},
		{"status", "-target", "nowhere"},
	}
	for _, args := range cases {
		if _, _, code, _ := runAgentsAgainst(t, args...); code == 0 {
			t.Errorf("loomuxd agents %q: exit 0, want an error", args)
		}
	}
	var out, errOut bytes.Buffer
	code := runAgents([]string{"status"}, func(string) string { return "" }, &out, &errOut)
	if code == 0 || !strings.Contains(errOut.String(), "LOOMUX_TOKEN") {
		t.Errorf("no token: exit %d, stderr %q; want it to ask for LOOMUX_TOKEN", code, errOut.String())
	}
}
