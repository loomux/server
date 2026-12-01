package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"
)

// `loomuxd agents` (LOOM-316) is a small client of the agent sign-in API:
// which agent CLIs are signed in on which target, and opening one's
// sign-in to attach to. It talks to a running server over HTTP and never
// opens the database: app.Build starts the server's sweepers and plugins,
// which a second process must not run.

const agentsUsage = `usage:
  loomuxd agents status [-target NAME|ID] [-refresh]
  loomuxd agents sign-in -target NAME|ID -agent TYPE [-restart] [-wait DURATION]
  loomuxd agents sign-in -close -target NAME|ID -agent TYPE

LOOMUX_URL is the server (default http://127.0.0.1:8080); LOOMUX_TOKEN a
session token from POST /api/v1/login.

sign-in prints the login URL and how to attach, then waits (default 3m,
0 to skip) and reports whether the agent signed in.
`

const defaultLoomuxURL = "http://127.0.0.1:8080"

// agentsClient calls the Loomux API with a session token.
type agentsClient struct {
	base  string
	token string
	http  *http.Client
}

// apiError is an error body the API returned.
type apiError struct {
	Status  int
	Message string `json:"error"`
	Code    string `json:"code"`
}

func (e *apiError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("the server answered %d", e.Status)
	}
	return fmt.Sprintf("%s (%s, %d)", e.Message, e.Code, e.Status)
}

// do sends method path with body as JSON (none when nil) and decodes the
// response into out (ignored when nil or 204).
func (c *agentsClient) do(method, path string, body, out any) error {
	return c.doCtx(context.Background(), method, path, body, out)
}

// doCtx is do bounded by ctx as well as the client's own timeout.
func (c *agentsClient) doCtx(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		e := &apiError{Status: resp.StatusCode}
		_ = json.Unmarshal(data, e)
		return e
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.Unmarshal(data, out)
}

type agentsTarget struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type agentsAttach struct {
	Via     string `json:"via"`
	Command string `json:"command"`
}

type agentsAgent struct {
	AgentType  string    `json:"agent_type"`
	Available  bool      `json:"available"`
	Version    string    `json:"version"`
	AuthStatus string    `json:"auth_status"`
	CheckedAt  time.Time `json:"checked_at"`
	Auth       *struct {
		State     string     `json:"state"`
		Method    string     `json:"method"`
		Plan      string     `json:"plan"`
		ExpiresAt *time.Time `json:"expires_at"`
		Problem   *struct {
			Kind       string    `json:"kind"`
			ObservedAt time.Time `json:"observed_at"`
		} `json:"problem"`
		RateLimit *struct {
			Resets string `json:"resets"`
		} `json:"rate_limit"`
		SignIn *agentsSignInSession `json:"sign_in"`
	} `json:"auth"`
}

// agentsSignInSession is an open sign-in session as the API returns it
// (LOOM-316, LOOM-317): where to attach, where to read its pane again,
// and — in the answer to the call that opened it — the login URL itself.
type agentsSignInSession struct {
	TmuxSession    string         `json:"tmux_session"`
	StartedAt      time.Time      `json:"started_at"`
	AttachCommand  string         `json:"attach_command"`
	AttachCommands []agentsAttach `json:"attach_commands"`
	CaptureCommand string         `json:"capture_command"`
	LoginURL       string         `json:"login_url"`
}

// signedIn says the agent is signed in as the API derives it: auth.state
// logged_in with no sign-in problem (an expiry or a problem wins over the
// CLI's own word), or rate_limited while the CLI itself says logged_in —
// a recorded usage limit outranks logged_in in the derived state but is
// still a signed-in agent. Only a server too old to send auth falls back
// to the CLI's auth_status.
func (a agentsAgent) signedIn() bool {
	if a.Auth == nil {
		return a.AuthStatus == "logged_in"
	}
	if a.Auth.Problem != nil {
		return false
	}
	return a.Auth.State == "logged_in" || (a.Auth.State == "rate_limited" && a.AuthStatus == "logged_in")
}

// signIn is the agent's open sign-in session, if any.
func (a agentsAgent) signIn() *agentsSignInSession {
	if a.Auth == nil {
		return nil
	}
	return a.Auth.SignIn
}

// state is the agent's one word for the table.
func (a agentsAgent) state() string {
	switch {
	case !a.Available:
		return "not installed"
	case a.Auth == nil || a.Auth.State == "":
		return "-"
	}
	return a.Auth.State
}

// attachLines are the ways to attach to the agent's open sign-in, the
// plain tmux command on the target last; none when none is open.
func (a agentsAgent) attachLines() []string {
	s := a.signIn()
	if s == nil {
		return nil
	}
	var lines []string
	for _, c := range s.AttachCommands {
		lines = append(lines, c.Via+": "+c.Command)
	}
	return append(lines, "on the target: "+s.AttachCommand)
}

// printSignInHelp prints what is beside the attach command (LOOM-317):
// where to read the whole login screen again when the URL has scrolled
// off, and that the CLI hides the pasted code.
func printSignInHelp(w io.Writer, s *agentsSignInSession) {
	if s == nil {
		return
	}
	if s.CaptureCommand != "" {
		fmt.Fprintf(w, "If the login URL scrolls off, print the whole screen on the target:\n  %s\n", s.CaptureCommand)
	}
	fmt.Fprintln(w, "The code won't echo as you type it: paste it once, then press Enter.")
}

// runAgents runs `loomuxd agents args…`, reading LOOMUX_URL and
// LOOMUX_TOKEN through getenv, and returns the exit status: 0, 1 for a
// failed call, 2 for a usage error.
func runAgents(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "status" && args[0] != "sign-in") {
		fmt.Fprint(stderr, agentsUsage)
		return 2
	}
	fs := flag.NewFlagSet("loomuxd agents "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", "", "the target, by name or ID")
	refresh := fs.Bool("refresh", false, "status: probe the targets now instead of showing their last probe")
	agent := fs.String("agent", "", "sign-in: the agent type (claude-code, codex)")
	restart := fs.Bool("restart", false, "sign-in: replace an open sign-in, or sign a signed-in agent in again")
	closeIt := fs.Bool("close", false, "sign-in: close the agent's sign-in session instead")
	wait := fs.Duration("wait", defaultSignInWait, "sign-in: how long to wait for the sign-in to finish after opening it; 0 doesn't wait")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	token := getenv("LOOMUX_TOKEN")
	if token == "" {
		fmt.Fprintln(stderr, "loomuxd agents: LOOMUX_TOKEN is not set: get a session token with POST /api/v1/login")
		return 2
	}
	base := strings.TrimRight(getenv("LOOMUX_URL"), "/")
	if base == "" {
		base = defaultLoomuxURL
	}
	c := &agentsClient{base: base, token: token, http: &http.Client{Timeout: 2 * time.Minute}}

	var err error
	if args[0] == "status" {
		err = agentsStatus(c, *target, *refresh, stdout)
	} else {
		if *target == "" || *agent == "" {
			fmt.Fprintln(stderr, "loomuxd agents sign-in: -target and -agent are required")
			return 2
		}
		err = agentsSignIn(c, *target, *agent, *restart, *closeIt, *wait, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "loomuxd agents:", err)
		return 1
	}
	return 0
}

// targetsMatching lists the server's targets, only the one named or with
// that ID when want is set (none such is an error).
func targetsMatching(c *agentsClient, want string) ([]agentsTarget, error) {
	var list struct {
		Targets []agentsTarget `json:"targets"`
	}
	if err := c.do(http.MethodGet, "/api/v1/targets", nil, &list); err != nil {
		return nil, err
	}
	if want == "" {
		return list.Targets, nil
	}
	for _, t := range list.Targets {
		if t.ID == want || t.Name == want {
			return []agentsTarget{t}, nil
		}
	}
	return nil, fmt.Errorf("no target named %q", want)
}

func agentsStatus(c *agentsClient, target string, refresh bool, stdout io.Writer) error {
	list, err := targetsMatching(c, target)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TARGET\tAGENT\tSTATE\tMETHOD\tPLAN\tEXPIRES\tCHECKED\tNOTE")
	type open struct {
		target, agent string
		lines         []string
		session       *agentsSignInSession
	}
	var opens []open
	for _, t := range list {
		var resp struct {
			Agents []agentsAgent `json:"agents"`
		}
		path := "/api/v1/targets/" + url.PathEscape(t.ID) + "/agents"
		method := http.MethodGet
		if refresh {
			path, method = "/api/v1/targets/"+url.PathEscape(t.ID)+"/probe", http.MethodPost
		}
		if err := c.do(method, path, nil, &resp); err != nil {
			fmt.Fprintf(tw, "%s\t-\t%s\t\t\t\t\t\n", t.Name, "error: "+err.Error())
			continue
		}
		for _, a := range resp.Agents {
			method, plan, expires, note := "", "", "", ""
			if a.Auth != nil {
				method, plan = a.Auth.Method, a.Auth.Plan
				if a.Auth.ExpiresAt != nil {
					expires = a.Auth.ExpiresAt.Local().Format("2006-01-02")
				}
				switch {
				case a.Auth.RateLimit != nil && a.Auth.RateLimit.Resets != "":
					note = "resets " + a.Auth.RateLimit.Resets
				case a.Auth.Problem != nil:
					note = "a turn saw: " + a.Auth.Problem.Kind
				}
				if a.Auth.SignIn != nil {
					note = strings.TrimPrefix(note+"; sign-in open", "; ")
				}
			}
			checked := ""
			if !a.CheckedAt.IsZero() {
				checked = a.CheckedAt.Local().Format("01-02 15:04")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.Name, a.AgentType, a.state(),
				dash(method), dash(plan), dash(expires), dash(checked), note)
			if lines := a.attachLines(); lines != nil {
				opens = append(opens, open{t.Name, a.AgentType, lines, a.signIn()})
			}
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, o := range opens {
		fmt.Fprintf(stdout, "\nSign-in open for %s on %s; attach and finish the login:\n", o.agent, o.target)
		for _, l := range o.lines {
			fmt.Fprintln(stdout, "  "+l)
		}
		printSignInHelp(stdout, o.session)
	}
	return nil
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// defaultSignInWait is how long `agents sign-in` waits for the login to
// finish by default (LOOM-317): enough to attach, approve in the browser
// and paste the code, without leaving a script hanging for long.
const defaultSignInWait = 3 * time.Minute

// agentsSignInPoll is the gap between checks while waiting. A variable
// so tests needn't wait seconds.
var agentsSignInPoll = 5 * time.Second

func agentsSignIn(c *agentsClient, target, agent string, restart, closeIt bool, wait time.Duration, stdout io.Writer) error {
	list, err := targetsMatching(c, target)
	if err != nil {
		return err
	}
	t := list[0]
	path := "/api/v1/targets/" + url.PathEscape(t.ID) + "/agents/" + url.PathEscape(agent) + "/sign-in"
	if closeIt {
		if err := c.do(http.MethodDelete, path, nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "The sign-in session for %s on %s is closed.\n", agent, t.Name)
		return nil
	}
	var resp struct {
		Agent  agentsAgent `json:"agent"`
		Opened bool        `json:"opened"`
		Reused bool        `json:"reused"`
	}
	if err := c.do(http.MethodPost, path, map[string]bool{"restart": restart}, &resp); err != nil {
		return err
	}
	session := resp.Agent.signIn()
	lines := resp.Agent.attachLines()
	if lines == nil {
		how := ""
		if resp.Agent.Auth != nil && resp.Agent.Auth.Method != "" {
			how = " (" + resp.Agent.Auth.Method + ")"
		}
		fmt.Fprintf(stdout, "%s on %s is already signed in%s: nothing to open. Use -restart to sign in again.\n",
			agent, t.Name, how)
		return nil
	}
	verb := "Loomux opened"
	if resp.Reused {
		verb = "Already open:"
	}
	fmt.Fprintf(stdout, "%s the sign-in for %s on %s.\n", verb, agent, t.Name)
	if session.LoginURL != "" {
		fmt.Fprintf(stdout, "The login URL, to open or copy without attaching:\n  %s\n", session.LoginURL)
	} else {
		fmt.Fprintln(stdout, "Loomux couldn't read the login URL yet: the capture command below shows it.")
	}
	fmt.Fprintln(stdout, "Attach and finish the login there:")
	for _, l := range lines {
		fmt.Fprintln(stdout, "  "+l)
	}
	printSignInHelp(stdout, session)
	if wait <= 0 {
		fmt.Fprintf(stdout, "Then check: loomuxd agents status -target %s -refresh\n", t.Name)
		return nil
	}
	return waitForSignIn(c, t, agent, resp.Agent, session, wait, stdout)
}

// waitForSignIn re-probes agent on t until the sign-in shows or wait runs
// out, and reports what happened (LOOM-317): the state change the person
// otherwise never sees after pasting the hidden code. "Still waiting" is
// not an error; a sign-in the agent reports as failed is. initial is the
// agent as the sign-in call answered: only a change from it counts, so a
// problem or an expiry that was the reason for signing in isn't taken for
// a new failure, and an agent signed in already (a -restart to switch
// accounts) isn't reported signed in before the new login finishes.
// Every sleep and request is bounded by the wait.
func waitForSignIn(c *agentsClient, t agentsTarget, agent string, initial agentsAgent, before *agentsSignInSession, wait time.Duration, stdout io.Writer) error {
	if initial.signedIn() {
		fmt.Fprintf(stdout, "\n%s on %s was already signed in when this sign-in opened, so Loomux can't tell when the new login finishes. "+
			"When it has, check with `loomuxd agents status -target %s -refresh`.\n", agent, t.Name, t.Name)
		return nil
	}
	var initialProblemKind string
	var initialProblemAt time.Time
	if initial.Auth != nil && initial.Auth.Problem != nil {
		initialProblemKind, initialProblemAt = initial.Auth.Problem.Kind, initial.Auth.Problem.ObservedAt
	}
	initialExpired := initial.Auth != nil && initial.Auth.State == "expired"

	fmt.Fprintf(stdout, "\nWaiting up to %s for the sign-in to finish; attach in another terminal (Ctrl-C to stop waiting).\n", wait)
	deadline := time.Now().Add(wait)
	state := initial.state()
	var lastErr error
	for {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		time.Sleep(min(agentsSignInPoll, left))
		if !time.Now().Before(deadline) {
			break
		}
		var resp struct {
			Agents []agentsAgent `json:"agents"`
		}
		path := "/api/v1/targets/" + url.PathEscape(t.ID) + "/probe"
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		err := c.doCtx(ctx, http.MethodPost, path, nil, &resp)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		var a agentsAgent
		found := false
		for _, candidate := range resp.Agents {
			if candidate.AgentType == agent {
				a, found = candidate, true
				break
			}
		}
		if !found {
			continue
		}
		state = a.state()
		// A problem counts only if it's new: another kind, or seen again
		// after the one the sign-in started with.
		if p := a.Auth; p != nil && p.Problem != nil &&
			(p.Problem.Kind != initialProblemKind || p.Problem.ObservedAt.After(initialProblemAt)) {
			return fmt.Errorf("the sign-in for %s on %s failed: the agent reports %q; run `loomuxd agents sign-in -restart -wait 0 -target %s -agent %s` and try again",
				agent, t.Name, a.Auth.Problem.Kind, t.Name, agent)
		}
		if a.Auth != nil && a.Auth.State == "expired" && !initialExpired {
			return fmt.Errorf("the sign-in for %s on %s failed: the agent reports the sign-in expired; run `loomuxd agents sign-in -restart -wait 0 -target %s -agent %s` and try again",
				agent, t.Name, t.Name, agent)
		}
		// Checked after every failure above, so a CLI that says logged in
		// while the sign-in is expired is never reported signed in.
		if a.signedIn() {
			fmt.Fprintf(stdout, "\nSigned in: %s on %s is %s now.\n", agent, t.Name, state)
			return nil
		}
		// The session gone while still signed out means the CLI's login
		// ended without one (a cancelled browser flow, a closed shell).
		if before != nil && (a.Auth == nil || a.Auth.SignIn == nil) {
			return fmt.Errorf("the sign-in session for %s on %s closed while the agent is still %s; run `loomuxd agents sign-in -restart -wait 0 -target %s -agent %s` to open it again",
				agent, t.Name, state, t.Name, agent)
		}
	}
	note := ""
	if lastErr != nil {
		note = " (the last check failed: " + lastErr.Error() + ")"
	}
	fmt.Fprintf(stdout, "\nStill waiting: %s on %s is %s%s. Check again with `loomuxd agents status -target %s -refresh`.\n",
		agent, t.Name, state, note, t.Name)
	return nil
}
