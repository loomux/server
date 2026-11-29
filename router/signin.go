package router

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

var (
	// ErrUnknownAgentType is returned for an agent type this server
	// doesn't have.
	ErrUnknownAgentType = errors.New("router: unknown agent type")
	// ErrNoSignIn is returned when an agent type has no sign-in command
	// to open (LOOM-316).
	ErrNoSignIn = errors.New("router: agent type has no sign-in")
)

// signInReuseFor is how old an open sign-in session may be and still be
// handed back rather than replaced: under registry.SignInSessionTTL, when
// the orphan sweep (hourly) kills it, with room for two sweeps.
const signInReuseFor = registry.SignInSessionTTL - 2*time.Hour

// The size a sign-in session's pane is created at (LOOM-317). Deliberately
// narrow: attaching from a terminal narrower than the pane shrinks it, and
// tmux pushes the lines that no longer fit off the top — where the login
// screen's ~465-character OAuth URL was, at the 220x50 other sessions use.
// A pane at least as wide as any client only grows on attach, which keeps
// the first screen whole; 80x24 still fits the URL wrapped, and the URL is
// also returned out of band (LoginURL).
const (
	signInWidth  = 80
	signInHeight = 24
)

// defaultSignInURLWait bounds how long PrepareSignIn lets the CLI print
// its login URL before answering without one: the CLI prints it within a
// second or two of starting, and the wait keeps the API call short.
// signInURLPoll is the gap between captures while waiting.
const (
	defaultSignInURLWait = 8 * time.Second
	signInURLPoll        = 200 * time.Millisecond
)

// SignInResult is what PrepareSignIn did (LOOM-316).
type SignInResult struct {
	// Agent is the agent's record after the probe, its sign-in session
	// included.
	Agent *registry.TargetAgent
	// Opened says a sign-in session was opened now; Reused that the one
	// already open was handed back. Neither: the agent is signed in.
	Opened bool
	Reused bool
	// LoginURL is the URL the sign-in CLI printed, captured from the
	// pane's visible screen (LOOM-317): where the person opens or copies
	// it without attaching. Empty when nothing that looked like a URL was
	// on screen; the pane is never returned, logged or stored.
	LoginURL string
}

// SignInSessionName is the tmux session agentType's sign-in runs in on a
// target (LOOM-316): one per agent type, with the prefix every Loomux
// session has, so the orphan sweep (LOOM-93) takes an abandoned one. The
// agent type is reduced to [a-z0-9-], never interpolated as is.
func SignInSessionName(agentType string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(agentType) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return targets.SessionPrefix + "signin-" + b.String()
}

// signInCommand is the sign-in session's command: the CLI's own login
// through the probed path, then — whatever became of it — the user's
// login shell, so a failed or cancelled login can be retried by hand in
// the same attach. Fixed configuration and a probed path only: nothing a
// caller or the routing model supplies.
func signInCommand(path string, args []string) string {
	var b strings.Builder
	b.WriteString(shellQuote(path))
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(shellQuote(a))
	}
	b.WriteString("\necho\n")
	b.WriteString("echo 'loomux: the sign-in command has ended. This shell is yours: run it again here, or exit to close this session.'\n")
	b.WriteString(`exec "${SHELL:-/bin/sh}" -l` + "\n")
	return b.String()
}

// authWordPattern is what a sign-in method or plan must look like to be
// kept (LOOM-316): one short word, so whatever a CLI prints, no free text
// (an email, an organisation's name) reaches the store or the API.
var authWordPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// authWord is s lower-cased if it is such a word, else "".
func authWord(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if !authWordPattern.MatchString(s) {
		return ""
	}
	return s
}

// signInProblemFor is the fixed word for the sign-in screen a turn
// stopped at, from the line the detector matched (LOOM-316). Never the
// line itself.
func signInProblemFor(detail string) string {
	l := strings.ToLower(detail)
	switch {
	case strings.Contains(l, "expired"):
		return registry.AgentSignInExpired
	case strings.Contains(l, "invalid"):
		return registry.AgentSignInInvalid
	default:
		return registry.AgentSignInSignedOut
	}
}

// lockSignIn holds targetID + agentType's sign-in lock until the returned
// func is called.
func (r *Router) lockSignIn(targetID, agentType string) (unlock func()) {
	v, _ := r.signInLocks.LoadOrStore(targetID+"\x00"+agentType, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// PrepareSignIn opens agentType's sign-in on targetID for a person to
// attach to (LOOM-316): the agent is probed; signed in by its own check,
// with no turn having seen a sign-in screen since, nothing is opened
// unless restart. Otherwise its sign-in session is opened — or, already
// open, handed back as is, so a half-done login is never killed by a
// second caller; restart replaces it. Loomux never types into it.
//
// An agent type unknown or without a sign-in is ErrUnknownAgentType or
// ErrNoSignIn, an unknown target registry.ErrNotFound, a CLI that isn't
// installed an *AgentUnavailableError.
func (r *Router) PrepareSignIn(ctx context.Context, targetID, agentType string, restart bool) (*SignInResult, error) {
	entry, err := r.agentTypes.Get(agentType)
	if err != nil {
		return nil, err
	}
	if entry.SignIn == nil || entry.Binary == "" {
		return nil, fmt.Errorf("%w: %q", ErrNoSignIn, agentType)
	}
	target, err := r.store.GetTarget(ctx, targetID)
	if err != nil {
		return nil, fmt.Errorf("router: prepare sign-in: %w", err)
	}
	res, err := r.prepareSignInLocked(ctx, target, agentType, entry, restart)
	if err != nil || (!res.Opened && !res.Reused) {
		return res, err
	}
	// The login URL is read after the lock is released, so a capture's
	// bounded wait never holds up a close, a dispatch or another prepare
	// queued on the same agent (LOOM-317 review). The session is looked up
	// by its fixed name, so a restart in between is read as the session
	// it now is.
	exec, err := r.newExecutor(target)
	if err != nil {
		return res, nil // a URL is a convenience; the sign-in is open
	}
	// A session opened just now (here, or by a dispatch a moment ago) gets
	// the full wait for its CLI to print; one open longer than that printed
	// long ago, so two captures in a row are enough.
	wait := r.signInURLWait
	if res.Reused && res.Agent.SignInStartedAt != nil && time.Since(*res.Agent.SignInStartedAt) > wait {
		wait = min(wait, 3*signInURLPoll)
	}
	url := signInLoginURL(ctx, exec, res.Agent.SignInSession, entry.SignIn.LoginURLs, wait)
	if url != "" && r.signInStillOpen(ctx, target.ID, agentType, res.Agent) {
		res.LoginURL = url
	}
	return res, nil
}

// signInStillOpen says, under the sign-in lock, that agentType's recorded
// sign-in on targetID is still the session rec describes (same name and
// start). A restart or close between the open and the capture made the
// URL belong to another attempt, or to none, so it isn't returned with
// this one's metadata.
func (r *Router) signInStillOpen(ctx context.Context, targetID, agentType string, rec *registry.TargetAgent) bool {
	unlock := r.lockSignIn(targetID, agentType)
	defer unlock()
	now, err := r.store.GetTargetAgent(ctx, targetID, agentType)
	if err != nil || now.SignInSession != rec.SignInSession || now.SignInStartedAt == nil || rec.SignInStartedAt == nil {
		return false
	}
	return now.SignInStartedAt.Equal(*rec.SignInStartedAt)
}

// prepareSignInLocked is PrepareSignIn's probe and open, under the
// sign-in lock.
func (r *Router) prepareSignInLocked(ctx context.Context, target *registry.Target, agentType string, entry AgentType, restart bool) (*SignInResult, error) {
	unlock := r.lockSignIn(target.ID, agentType)
	defer unlock()
	rec, err := r.probeAgentWith(ctx, target, agentType, entry, true)
	if err != nil {
		return nil, fmt.Errorf("router: prepare sign-in: %w", err)
	}
	if !rec.Available {
		return nil, &AgentUnavailableError{AgentType: agentType, TargetID: target.ID, TargetName: target.Name}
	}
	if !restart && rec.AuthStatus == registry.AgentAuthLoggedIn && rec.SignInProblem == "" {
		return &SignInResult{Agent: rec}, nil
	}
	return r.openSignIn(ctx, target, agentType, entry, rec, restart)
}

// openSignIn opens agentType's sign-in session on target, rec being its
// probed record; the caller holds the sign-in lock. A session already
// there is reused unless restart, or unless it isn't recorded or is older
// than signInReuseFor, when it is replaced. It never reads the pane: the
// API's PrepareSignIn reads the login URL afterwards, outside the lock;
// a dispatch's own sign-in never does (LOOM-317).
func (r *Router) openSignIn(ctx context.Context, target *registry.Target, agentType string, entry AgentType,
	rec *registry.TargetAgent, restart bool) (*SignInResult, error) {
	if rec.Path == "" {
		return nil, &AgentUnavailableError{AgentType: agentType, TargetID: target.ID, TargetName: target.Name}
	}
	exec, err := r.newExecutor(target)
	if err != nil {
		return nil, fmt.Errorf("router: open sign-in: %w", err)
	}
	name := SignInSessionName(agentType)
	alive, err := exec.HasSession(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("router: open sign-in: %w", err)
	}
	// Only a recorded session young enough to outlive the next orphan
	// sweeps is handed back; an unrecorded or old one is replaced, so a
	// caller is never given a session about to be swept, or one the API
	// no longer reports (codex review).
	if alive && !restart && rec.SignInSession == name && rec.SignInStartedAt != nil &&
		time.Since(*rec.SignInStartedAt) < signInReuseFor {
		return &SignInResult{Agent: rec, Reused: true}, nil
	}
	if alive {
		if err := exec.KillSession(ctx, name); err != nil {
			return nil, fmt.Errorf("router: open sign-in: replace the open session: %w", err)
		}
	}
	if err := exec.NewSessionSize(ctx, name, "", signInCommand(rec.Path, entry.SignIn.Args), signInWidth, signInHeight); err != nil {
		return nil, fmt.Errorf("router: open sign-in: %w", err)
	}
	now := time.Now().UTC()
	if err := r.store.SetAgentSignInSession(ctx, target.ID, agentType, name, now); err != nil {
		// Unrecorded, nothing would ever close it but the orphan sweep.
		_ = exec.KillSession(context.WithoutCancel(ctx), name)
		return nil, fmt.Errorf("router: open sign-in: %w", err)
	}
	rec.SignInSession, rec.SignInStartedAt = name, &now
	r.logger.Info("agent sign-in opened", "target_id", target.ID, "agent_type", agentType, "session", name)
	return &SignInResult{Agent: rec, Opened: true}, nil
}

// signInURLPattern is what a login URL looks like in captured pane text:
// http(s) up to the first character a URL can't hold. The OAuth URL is
// one long token, so it stays whole in one match.
var signInURLPattern = regexp.MustCompile(`https?://[A-Za-z0-9\-._~:/?#\[\]@!$&'()*+,;=%]+`)

// maxLoginURL bounds a login URL: Claude Code's OAuth URL is about 465
// characters; anything far longer isn't one.
const maxLoginURL = 4096

// signInURLFrom is the login URL in pane: the one https URL there that
// matches one of the agent type's login URL shapes (exact host and path,
// every required query parameter present and non-empty), at most
// maxLoginURL long. A documentation link, any other link, or a URL cut
// off before its parameters is never taken; two different matches are
// ambiguous and give none. Trailing sentence punctuation a screen puts
// after a link is dropped. The result is a copy, so nothing else of the
// pane (a device code beside the URL) stays reachable through it.
func signInURLFrom(pane string, shapes []LoginURL) string {
	found := ""
	for _, m := range signInURLPattern.FindAllString(pane, -1) {
		m = strings.TrimRight(m, ".,;:!?")
		if len(m) > maxLoginURL || !loginURLMatches(m, shapes) || m == found {
			continue
		}
		if found != "" {
			return "" // two different login URLs: can't tell which
		}
		found = m
	}
	return strings.Clone(found)
}

// loginURLMatches says whether raw is an https URL of one of shapes.
func loginURLMatches(raw string, shapes []LoginURL) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	q := u.Query()
	for _, sh := range shapes {
		if host != sh.Host || u.Path != sh.Path {
			continue
		}
		if !slices.ContainsFunc(sh.Params, func(p string) bool { return q.Get(p) == "" }) {
			return true
		}
	}
	return false
}

// signInLoginURL reads the sign-in CLI's URL from session's visible pane.
// With wait > 0 it polls until the same URL shows in two captures in a
// row (so one the CLI was still printing isn't taken) or wait runs out,
// returning no URL rather than an uncertain one; with wait 0 it looks
// once. PrepareSignIn waits on a reused session as on a new one: a
// dispatch may have opened it a moment ago, still printing. Any capture or
// target error is taken as "not there yet" and is never logged: a URL is
// a convenience, never a reason to fail the sign-in (LOOM-317).
func signInLoginURL(ctx context.Context, exec targets.TargetExecutor, session string, shapes []LoginURL, wait time.Duration) string {
	capture := func() string {
		pane, err := exec.CapturePane(ctx, session)
		if err != nil {
			return ""
		}
		return signInURLFrom(pane, shapes)
	}
	if wait <= 0 {
		return capture()
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	last := ""
	for {
		url := capture()
		if url != "" && url == last {
			return url
		}
		last = url
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(signInURLPoll):
		}
	}
}

// CloseSignIn closes agentType's sign-in session on targetID, if one is
// open, and forgets it (LOOM-316).
func (r *Router) CloseSignIn(ctx context.Context, targetID, agentType string) error {
	if _, err := r.agentTypes.Get(agentType); err != nil {
		return err
	}
	target, err := r.store.GetTarget(ctx, targetID)
	if err != nil {
		return fmt.Errorf("router: close sign-in: %w", err)
	}
	unlock := r.lockSignIn(targetID, agentType)
	defer unlock()
	if err := r.closeSignInSession(ctx, target, agentType); err != nil {
		return fmt.Errorf("router: close sign-in: %w", err)
	}
	if err := r.store.SetAgentSignInSession(ctx, targetID, agentType, "", time.Time{}); err != nil &&
		!errors.Is(err, registry.ErrNotFound) {
		return fmt.Errorf("router: close sign-in: %w", err)
	}
	return nil
}

// closeSignInSession kills agentType's sign-in session on target if it
// is there.
func (r *Router) closeSignInSession(ctx context.Context, target *registry.Target, agentType string) error {
	exec, err := r.newExecutor(target)
	if err != nil {
		return err
	}
	name := SignInSessionName(agentType)
	alive, err := exec.HasSession(ctx, name)
	if err != nil || !alive {
		return err
	}
	return exec.KillSession(ctx, name)
}

// signInDone closes rec's sign-in session and forgets it — and, with
// clearProblem, any sign-in problem a turn saw: the agent is signed in now
// (LOOM-316). A finished turn passes false, having cleared only what was
// seen before it started. Best effort: a session that can't be killed is
// left to the orphan sweep.
func (r *Router) signInDone(ctx context.Context, target *registry.Target, rec *registry.TargetAgent, clearProblem bool) {
	log := r.logger.With("target_id", target.ID, "agent_type", rec.AgentType, "session", rec.SignInSession)
	if err := r.closeSignInSession(ctx, target, rec.AgentType); err != nil {
		log.Warn("agent sign-in session not closed", "error", err)
	}
	if err := r.store.SetAgentSignInSession(ctx, target.ID, rec.AgentType, "", time.Time{}); err != nil {
		log.Warn("agent sign-in session not forgotten", "error", err)
	}
	rec.SignInSession, rec.SignInStartedAt = "", nil
	if clearProblem {
		if err := r.store.SetAgentSignInProblem(ctx, target.ID, rec.AgentType, "", time.Time{}); err != nil {
			log.Warn("agent sign-in problem not cleared", "error", err)
		}
		rec.SignInProblem, rec.SignInProblemAt = "", nil
	}
	log.Info("agent signed in; sign-in session closed")
}

// injectsAny reports whether secrets — what a launch injects from the
// vault — set any of names.
func injectsAny(secrets map[string]string, names []string) bool {
	for _, n := range names {
		if _, ok := secrets[n]; ok {
			return true
		}
	}
	return false
}

// signInAlternative is the other way to sign entry in, for a reply:
// ", or store an ANTHROPIC_API_KEY credential for claude-code" — or ""
// for an agent no vault credential signs in (Codex).
func signInAlternative(entry AgentType, agentType string) string {
	if entry.SignIn == nil || len(entry.SignIn.CredentialEnv) == 0 {
		return ""
	}
	return ", or store an " + entry.SignIn.CredentialEnv[0] + " credential for " + agentType
}

// signInRequired is the dispatch gate's error (LOOM-316): the probe just
// before a launch found agentType signed out on target, with no vault key
// to sign it in, so instead of a launch that can only stop at the sign-in
// screen its sign-in is opened and named.
func (r *Router) signInRequired(ctx context.Context, target *registry.Target, agentType string, entry AgentType,
	rec *registry.TargetAgent) error {
	unlock := r.lockSignIn(target.ID, agentType)
	defer unlock()
	reason := fmt.Sprintf("agent %q on %s isn't signed in", agentType, target.Name)
	res, err := r.openSignIn(ctx, target, agentType, entry, rec, false)
	if err != nil {
		r.logger.Warn("agent sign-in not opened", "target_id", target.ID, "agent_type", agentType, "error", err)
		return &classedError{class: registry.ErrorClassLoginRequired, msg: fmt.Sprintf(
			"router: dispatch: %s, and Loomux couldn't open its sign-in there. Sign it in on %s yourself%s, "+
				"then send your message again", reason, target.Name, signInAlternative(entry, agentType))}
	}
	r.logger.Info("dispatch stopped for an agent sign-in", "target_id", target.ID, "agent_type", agentType,
		"session", res.Agent.SignInSession)
	return &classedError{class: registry.ErrorClassLoginRequired, msg: fmt.Sprintf(
		"router: dispatch: %s. Loomux opened its sign-in there: attach on %s with `%s` and finish the login%s, "+
			"then send your message again", reason, target.Name,
		targets.AttachCommand(r.tmuxSocket, res.Agent.SignInSession), signInAlternative(entry, agentType))}
}

// taskAgent is task's agent type entry and target, when it is a probed
// agent CLI; ok false otherwise (no Binary, or its workspace or target
// gone).
func (r *Router) taskAgent(ctx context.Context, task *registry.Task) (entry AgentType, target *registry.Target, ok bool) {
	entry, err := r.agentTypes.Get(task.AgentType)
	if err != nil || entry.Binary == "" {
		return entry, nil, false
	}
	ws, err := r.store.GetWorkspace(ctx, task.WorkspaceID)
	if err != nil {
		return entry, nil, false
	}
	target, err = r.store.GetTarget(ctx, ws.TargetID)
	if err != nil {
		return entry, nil, false
	}
	return entry, target, true
}

// signInAfterScreen records the sign-in screen task's turn stopped at
// against its agent on its target, and opens that agent's sign-in
// (LOOM-316). It returns the sign-in session's attach command, or "" if
// none could be opened, and the other way to sign the agent in
// (signInAlternative).
func (r *Router) signInAfterScreen(ctx context.Context, task *registry.Task, a *registry.Attention) (attach, alternative string) {
	entry, target, ok := r.taskAgent(ctx, task)
	if !ok {
		return "", ""
	}
	alternative = signInAlternative(entry, task.AgentType)
	log := r.logger.With("task_id", task.ID, "target_id", target.ID, "agent_type", task.AgentType)
	if err := r.store.SetAgentSignInProblem(ctx, target.ID, task.AgentType, signInProblemFor(a.Detail),
		time.Now().UTC()); err != nil && !errors.Is(err, registry.ErrNotFound) {
		log.Warn("agent sign-in problem not recorded", "error", err)
	}
	if entry.SignIn == nil {
		return "", alternative
	}
	unlock := r.lockSignIn(target.ID, task.AgentType)
	defer unlock()
	rec, err := r.store.GetTargetAgent(ctx, target.ID, task.AgentType)
	if err != nil {
		log.Warn("agent sign-in not opened", "error", err)
		return "", alternative
	}
	res, err := r.openSignIn(ctx, target, task.AgentType, entry, rec, false)
	if err != nil {
		log.Warn("agent sign-in not opened", "error", err)
		return "", alternative
	}
	return targets.AttachCommand(r.tmuxSocket, res.Agent.SignInSession), alternative
}

// noteRateLimit records the usage limit task's turn hit against its agent
// on its target (LOOM-316).
func (r *Router) noteRateLimit(ctx context.Context, task *registry.Task, resets string) {
	_, target, ok := r.taskAgent(ctx, task)
	if !ok {
		return
	}
	if err := r.store.SetAgentRateLimit(ctx, target.ID, task.AgentType, time.Now().UTC(), resets); err != nil &&
		!errors.Is(err, registry.ErrNotFound) {
		r.logger.Warn("agent rate limit not recorded", "task_id", task.ID, "error", err)
	}
}

// noteTurnFinished is told of a turn of task's agent that finished
// normally, which started at start (LOOM-316): whatever an earlier turn
// saw before it started — a sign-in screen, a usage limit — is over, and
// a sign-in session opened before it is done with. What was seen or
// opened since (a concurrent turn, a restarted sign-in) is kept.
func (r *Router) noteTurnFinished(ctx context.Context, task *registry.Task, start time.Time) {
	_, target, ok := r.taskAgent(ctx, task)
	if !ok {
		return
	}
	rec, err := r.store.GetTargetAgent(ctx, target.ID, task.AgentType)
	if err != nil {
		return
	}
	if rec.SignInProblem != "" || rec.LimitedAt != nil {
		if err := r.store.ClearAgentTurnIssues(ctx, target.ID, task.AgentType, start); err != nil {
			r.logger.Warn("agent turn issues not cleared", "task_id", task.ID, "error", err)
		}
	}
	if rec.SignInSession == "" {
		return
	}
	unlock := r.lockSignIn(target.ID, task.AgentType)
	defer unlock()
	// Read again under the lock: the session may have been restarted.
	if rec, err = r.store.GetTargetAgent(ctx, target.ID, task.AgentType); err != nil {
		return
	}
	if rec.SignInSession != "" && rec.SignInStartedAt != nil && rec.SignInStartedAt.Before(start) {
		r.signInDone(ctx, target, rec, false)
	}
}
