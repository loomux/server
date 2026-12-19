package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/credentials"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

// One-shot runs (LOOM-351): an agent run headless for one prompt — `claude
// -p`, `codex exec` — in the workspace, with stdin closed, no pane and a
// time limit, its stdout captured to the task (registry.TaskKindOneShot)
// and returned as the reply. A headless reviewer can't receive a stray
// paste: there is nothing to paste into.
//
// The run is detached on the target and polled, not held open on one ssh
// connection: a review takes minutes, longer than a single RunOnce may
// last (targets' 2-minute bound), and a dropped connection mustn't lose
// it. Its files live in a private directory under the marker directory
// (completion.ResolveMarkerDir, 0700): prompt (the agent's stdin), out
// (stdout), err (stderr), pid and rc (the exit status, written last, by
// rename).
//
// The prompt is the agent's stdin, a file: never a command-line argument,
// which ps shows every user on the target (review of #608), and never a
// terminal or a pipe anyone writes to.

// OneShotArgs is how an agent type's CLI runs one prompt headless and
// prints its reply on stdout (LOOM-351). It reads the prompt from stdin.
type OneShotArgs struct {
	// Args follow LaunchTemplate and select the headless form, e.g.
	// Claude Code's ["-p", "--output-format", "text"] or Codex's ["exec"].
	Args []string
	// StdinArgs end the command and tell the CLI its prompt is on stdin,
	// e.g. Codex's ["-"]; Claude Code's -p reads stdin with none.
	StdinArgs []string
	// PermissionArgs and PermissionModes are as LaunchProfile's, in the
	// headless form's own flags (codex exec takes a sandbox, no approval
	// policy: nobody is there to approve).
	PermissionArgs  []string
	PermissionModes map[string][]string
}

const (
	// defaultOneShotTimeout bounds a one-shot run unless WithOneShotTimeout
	// sets another limit.
	defaultOneShotTimeout = 30 * time.Minute
	// defaultOneShotPoll is how often a run's exit status is looked for.
	defaultOneShotPoll = 2 * time.Second
	// oneShotKillAfter is how long the target's own timeout(1) waits after
	// its TERM before a KILL.
	oneShotKillAfter = 30 * time.Second
	// oneShotStderrTail bounds the stderr kept for a failed run.
	oneShotStderrTail = 4 << 10
	// oneShotRedactMargin is read past what is kept, so output is redacted
	// before it is cut: a secret the cut would split still matches whole
	// (review of #608). It is the longest a vault value can be, so a value
	// that starts before the cut always ends inside the read.
	oneShotRedactMargin = registry.MaxCredentialValue
	// oneShotStopWait is how long stopping a run waits for it to end after
	// its TERM before a KILL: past timeout(1)'s own KILL, when it has one.
	oneShotStopWait = oneShotKillAfter + 15*time.Second
	// oneShotTruncatedNote ends output cut at registry.MaxOneShotOutput.
	oneShotTruncatedNote = "\n\n[output cut at 128 KiB]"
)

// WithOneShot asks for the agent this dispatch would launch to run headless
// for this one message instead (LOOM-351). Set only from the dispatch
// API's one_shot field; like WithPersona it is kept out of what the
// routing model is given.
func WithOneShot() DispatchOption {
	return func(o *DispatchOptions) { o.oneShot = true }
}

// WithOneShotTimeout bounds a one-shot run (LOOM-351): past it the run is
// stopped and its task failed with class timeout. Zero or negative keeps
// the default, 30 minutes.
func WithOneShotTimeout(d time.Duration) Option {
	return func(r *Router) {
		if d > 0 {
			r.oneShotTimeout = d
		}
	}
}

// WithOneShotPoll sets how often a one-shot run's exit is looked for.
// Zero or negative keeps the default, 2 seconds. For tests.
func WithOneShotPoll(d time.Duration) Option {
	return func(r *Router) {
		if d > 0 {
			r.oneShotPoll = d
		}
	}
}

// checkOneShotPermissionMode is checkPermissionMode for the headless form:
// with StrictModes, only a mode OneShot.PermissionModes lists (or none)
// runs.
func (at AgentType) checkOneShotPermissionMode(mode string) error {
	if mode == "" || !at.Profile.StrictModes {
		return nil
	}
	if _, ok := at.OneShot.PermissionModes[mode]; !ok {
		return fmt.Errorf("%w for a one-shot: %q", ErrPermissionModeUnsupported, mode)
	}
	return nil
}

func (at AgentType) oneShotPermissionArgs(mode string) []string {
	if args, ok := at.OneShot.PermissionModes[mode]; ok && mode != "" {
		return args
	}
	return at.OneShot.PermissionArgs
}

// oneShotCommand is the headless invocation: LaunchTemplate, the one-shot
// args, its permission args for permissionMode, flags (a persona's and a
// pin's, launchFlags), then StdinArgs, each shell-quoted. The prompt is
// not on it: the run's stdin. No completion hook: the process exiting is
// the signal.
func (at AgentType) oneShotCommand(permissionMode string, flags []string) string {
	args := append([]string{}, at.OneShot.Args...)
	args = append(args, at.oneShotPermissionArgs(permissionMode)...)
	args = append(args, flags...)
	args = append(args, at.OneShot.StdinArgs...)
	var b strings.Builder
	b.WriteString(at.LaunchTemplate)
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(shellQuote(arg))
	}
	return b.String()
}

// oneShotStartScript writes prompt to a file in jobDir (0600, in a 0700
// directory, from a quoted heredoc, so it is only ever data) and starts
// command detached in dir with that file as its stdin, its stdout and
// stderr to files in jobDir, under the target's timeout(1) when it has
// one. It returns once pid is written (review of #608: a stop must find
// it), or fails. rc is written last, by rename, with the exit status; pid
// is the process to signal to stop it (timeout, which passes the signal
// on, or the agent itself), and pidid that process's identity
// (oneShotIdentFunc), written before pid, which a stop checks before it
// signals (review of #608).
//
// Its variables are LOOMUX_-prefixed: the agent's env file is sourced in
// the same shell, and a credential named D or T mustn't redirect the run
// (review of #608). The agent runs with the target's own umask, not the
// 077 its files are made under. A run given up on (the abandoned mark)
// removes its own files when it ends, whichever side saw the mark first.
func oneShotStartScript(jobDir, dir, command, prompt string, limit time.Duration) string {
	d := shellQuote(jobDir)
	secs := strconv.Itoa(int(limit.Seconds()))
	kill := strconv.Itoa(int(oneShotKillAfter.Seconds()))
	terminator := "LOOMUX_PROMPT_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	for strings.Contains(prompt, terminator) {
		terminator = "LOOMUX_PROMPT_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	return "LOOMUX_ONESHOT_UMASK=$(umask)\n" +
		"umask 077\n" +
		"LOOMUX_ONESHOT_DIR=" + d + "\n" +
		`mkdir -p "$LOOMUX_ONESHOT_DIR" || exit 1` + "\n" +
		`[ -e "$LOOMUX_ONESHOT_DIR/abandoned" ] && exit 1` + "\n" +
		`cat >"$LOOMUX_ONESHOT_DIR/prompt" <<'` + terminator + "' || exit 1\n" + prompt + "\n" + terminator + "\n" +
		// Made here, 0600, so they stay private once the umask is the
		// agent's: redirecting onto a file keeps its mode.
		`: >"$LOOMUX_ONESHOT_DIR/out" && : >"$LOOMUX_ONESHOT_DIR/err" || exit 1` + "\n" +
		"cd " + shellQuote(dir) + " || exit 1\n" +
		"LOOMUX_ONESHOT_TIMEOUT=\n" +
		`if command -v timeout >/dev/null 2>&1; then LOOMUX_ONESHOT_TIMEOUT="timeout -k ` + kill + " " + secs + `"; fi` + "\n" +
		oneShotIdentFunc +
		"(\n" +
		`  umask "$LOOMUX_ONESHOT_UMASK"` + "\n" +
		"  " + command + ` <"$LOOMUX_ONESHOT_DIR/prompt" >"$LOOMUX_ONESHOT_DIR/out" 2>"$LOOMUX_ONESHOT_DIR/err" &` + "\n" +
		"  LOOMUX_ONESHOT_PID=$!\n" +
		// The identity first: a stop that finds pid finds it too. One
		// that can't be read leaves pidid empty, and nothing signals the
		// run but timeout(1) and its own self-stop below.
		`  loomux_ident "$LOOMUX_ONESHOT_PID" >"$LOOMUX_ONESHOT_DIR/pidid.tmp" 2>/dev/null; mv -f "$LOOMUX_ONESHOT_DIR/pidid.tmp" "$LOOMUX_ONESHOT_DIR/pidid"` + "\n" +
		// Given up on while starting (abandonOneShot marks that before it
		// reads pid), or pid not recorded: the run stops itself. Its own
		// child, not yet waited for, so the pid can't have been reused.
		`  if ! { echo "$LOOMUX_ONESHOT_PID" >"$LOOMUX_ONESHOT_DIR/pid.tmp" && mv -f "$LOOMUX_ONESHOT_DIR/pid.tmp" "$LOOMUX_ONESHOT_DIR/pid"; } || [ -e "$LOOMUX_ONESHOT_DIR/abandoned" ]; then kill -TERM "$LOOMUX_ONESHOT_PID" 2>/dev/null; fi` + "\n" +
		`  wait "$LOOMUX_ONESHOT_PID"` + "\n" +
		`  echo $? >"$LOOMUX_ONESHOT_DIR/rc.tmp" && mv -f "$LOOMUX_ONESHOT_DIR/rc.tmp" "$LOOMUX_ONESHOT_DIR/rc"` + "\n" +
		`  if [ -e "$LOOMUX_ONESHOT_DIR/abandoned" ]; then cd "$LOOMUX_ONESHOT_DIR" && rm -f ` + oneShotFiles + `; fi` + "\n" +
		`) </dev/null >/dev/null 2>&1 &` + "\n" +
		"i=0\n" +
		`while [ ! -s "$LOOMUX_ONESHOT_DIR/pid" ]; do` + "\n" +
		// Given up on meanwhile: the run stops and cleans up itself.
		`  [ -e "$LOOMUX_ONESHOT_DIR/abandoned" ] && { echo "loomux: the one-shot was given up on while starting" >&2; exit 1; }` + "\n" +
		`  i=$((i+1)); [ "$i" -gt 100 ] && { echo "loomux: the one-shot didn't start" >&2; exit 1; }` + "\n" +
		"  sleep 0.1 2>/dev/null || sleep 1\n" +
		"done\n"
}

// oneShotFiles are a run's files in its directory, every one but the
// abandoned mark, which a start still running must see.
const oneShotFiles = "prompt out err pid pid.tmp pidid pidid.tmp rc rc.tmp"

// oneShotIdentFunc defines loomux_ident, which prints process $1's
// identity: its start time, from /proc/$1/stat (field 22, counted after
// the command name, which may hold spaces, in clock ticks since boot, so
// with the boot id in front) or else ps -o lstart (BSD, macOS: to the
// second); nothing when the process is gone. A pid, once its process has
// ended, can name another: the start time tells them apart (review of
// #608). lstart's one-second resolution could only confuse a run with a
// process that took its pid within the second it ended in, and a stop
// looks for rc, written as the run ends, before it compares.
const oneShotIdentFunc = `loomux_ident() { if [ -r "/proc/$1/stat" ]; then s=$(sed 's/.*) //' "/proc/$1/stat" 2>/dev/null | cut -d' ' -f20) && [ -n "$s" ] && echo "$(cat /proc/sys/kernel/random/boot_id 2>/dev/null):$s"; else ps -o lstart= -p "$1" 2>/dev/null; fi; }` + "\n"

// oneShotPrefix puts the target's timeout(1), when it has one, in front of
// the agent's command, after its environment: credentials sourced from
// the env file and the env assignments, which then reach the agent
// through timeout.
func oneShotPrefix(envFileSource, envPrefix, launch string) string {
	return envFileSource + envPrefix + "$LOOMUX_ONESHOT_TIMEOUT " + launch
}

// runOneShot runs agentType headless in workspaceID for this one message
// (LOOM-351) and returns its stdout as the reply. It never touches the
// conversation's open task, if any, and never leaves one open itself: the
// task it records is completed or failed before it returns.
func (r *Router) runOneShot(ctx context.Context, workspaceID, conversationID, agentType, message, agentText string) (reply string, err error) {
	start := time.Now()
	log := r.logger.With("conversation_id", conversationID, "workspace_id", workspaceID, "agent_type", agentType, "one_shot", true)
	var taskID string
	failClass := registry.ErrorClassLaunchFailed
	defer func() { r.failTurnOnError(ctx, log, taskID, failClass, err) }()

	entry, err := r.agentTypes.Get(agentType)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	if entry.OneShot == nil {
		return "", &classedError{class: registry.ErrorClassLaunchFailed,
			msg: fmt.Sprintf("router: dispatch: %s can't run headless, so this one-shot ran nothing", agentType)}
	}
	ws, err := r.store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	if err := r.checkModeEarly(ctx, ws, entry, agentType); err != nil {
		return "", err
	}
	// A one-shot is a fresh agent: naming no persona, it runs as the
	// conversation's (LOOM-350, review of #607), checked as any other.
	if ctx, err = r.withConversationPersona(ctx, conversationID); err != nil {
		return "", err
	}
	lr := launchRequestFrom(ctx)
	persona := lr.persona
	if err := r.checkPersonaEarly(ctx, ws, entry, agentType, persona); err != nil {
		return "", lr.explain(err)
	}
	resolvedPath, secrets, err := r.agentPreflight(ctx, ws, entry, agentType)
	if err != nil {
		return "", err
	}
	// The env file is sourced in the start script's own shell: a secret
	// named like its state, or like a variable the shell runs by (PATH,
	// IFS), would redirect or break the run. The credentials API refuses
	// such names; one stored before it did fails the run rather than reach
	// that shell (review of #608).
	for name := range secrets {
		if credentials.ReservedName(name) {
			return "", &classedError{class: registry.ErrorClassLaunchFailed,
				msg: fmt.Sprintf("router: dispatch: credential %q has a name the shell or Loomux reserves; rename it to run a one-shot", name)}
		}
	}

	// A one-shot starts fresh: what was said before goes in front, as for a
	// fresh pane.
	prompt := agentText
	if note := turnLogFrom(ctx).agentNote; note != "" {
		prompt = note + "\n\n" + prompt
	}
	earlier, err := r.earlierConversation(ctx, conversationID, workspaceID, message)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	if earlier != "" {
		prompt = earlier + "\n\n" + prompt
	}
	if err := checkMessageSize(prompt); err != nil {
		return "", err
	}

	exec, err := r.executorForWorkspace(ctx, workspaceID)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}

	id := uuid.NewString()
	env, err := r.writeAgentEnv(ctx, workspaceID, id, secrets)
	if err != nil {
		return "", err
	}
	started := false
	defer func() {
		if !started {
			env.remove()
		}
	}()
	envPrefix, err := credentials.ShellEnvPrefix(map[string]string{"LOOMUX_TASK_ID": id})
	if err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	// The persona's guard isn't needed here: the run starts in a fresh
	// shell like the one launchFlags checked in, not a tmux pane.
	target, flags, pin, _, err := r.launchFlags(ctx, workspaceID, ws, entry, agentType, persona, env)
	if err != nil {
		return "", lr.explain(err)
	}
	// The headless form has its own mode flags: with StrictModes a mode it
	// doesn't map is refused too, not run on its defaults (LOOM-301).
	if err := entry.checkOneShotPermissionMode(target.PermissionMode); err != nil {
		return "", fmt.Errorf("router: dispatch: target %q: %s: %w", target.Name, agentType, err)
	}
	launch := withResolvedBinary(entry.oneShotCommand(target.PermissionMode, flags), entry.Binary, resolvedPath)

	task, err := r.orch.StartOneShot(ctx, workspaceID, conversationID, agentType, id,
		orchestrator.WithAgentArgs(pin), orchestrator.WithPersona(persona))
	if task != nil {
		taskID = task.ID
	}
	if err != nil {
		return "", fmt.Errorf("router: dispatch: launch: %w", err)
	}
	log = log.With("task_id", task.ID)
	jobDir, err := r.oneShotJobDir(ctx, exec, task.ID)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	limit := r.oneShotTimeout

	// Started: the agent sources the env file and deletes it itself.
	if out, err := exec.RunOnce(ctx, oneShotStartScript(jobDir, ws.Path, oneShotPrefix(env.source, envPrefix, launch), prompt, limit+oneShotKillAfter)); err != nil {
		// The target may have started it before the call failed (a cancel,
		// a dropped connection): stopped and removed, best effort (review
		// of #608).
		r.abandonOneShot(ctx, log, exec, jobDir)
		// Never wrapped: the error quotes the script, prompt and all.
		msg := "router: dispatch: could not start the one-shot on the target"
		if line, _, _ := strings.Cut(strings.TrimSpace(out), "\n"); line != "" {
			msg += ": " + line
		}
		if errors.Is(err, targets.ErrUnreachable) {
			return "", fmt.Errorf("%s: %w", msg, targets.ErrUnreachable)
		}
		return "", errors.New(msg)
	}
	started = true
	log.Info("one-shot started")
	defer func() {
		_, _ = exec.RunOnce(context.WithoutCancel(ctx), "rm -rf "+shellQuote(jobDir))
	}()

	failClass = registry.ErrorClassWaitFailed
	exitCode, err := r.awaitOneShot(ctx, exec, jobDir, limit)
	if err != nil {
		r.stopOneShot(ctx, log, exec, jobDir)
		if errors.Is(err, errOneShotTimeout) {
			failClass = registry.ErrorClassTimeout
			return "", &classedError{class: registry.ErrorClassTimeout,
				msg: fmt.Sprintf("router: dispatch: the %s one-shot didn't finish within %s and was stopped", agentType, limit)}
		}
		if errors.Is(context.Cause(ctx), orchestrator.ErrCancelled) {
			failClass = registry.ErrorClassCancelled
		}
		return "", fmt.Errorf("router: dispatch: one-shot: %w", err)
	}

	failClass = registry.ErrorClassRelayFailed
	output, stderrTail, err := r.collectOneShot(ctx, exec, jobDir, exitCode != 0, secrets)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: one-shot output: %w", err)
	}
	if err := r.orch.FinishOneShot(ctx, task.ID, registry.TaskStatusRunning, exitCode, output, stderrTail); err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	log.Info("one-shot finished", "exit_code", exitCode, "output_bytes", len(output), "duration_ms", time.Since(start).Milliseconds())
	if exitCode != 0 {
		detail := ""
		if line := lastLine(stderrTail); line != "" {
			detail = ": " + line
		}
		return "", &classedError{class: registry.ErrorClassAgentExited,
			msg: fmt.Sprintf("router: dispatch: the %s one-shot exited with status %d%s", agentType, exitCode, detail)}
	}
	reply = output
	if strings.TrimSpace(reply) == "" {
		reply = fmt.Sprintf("The %s one-shot finished with no output.", agentType)
	}
	if err := r.logTurn(ctx, conversationID, task.ID, message, reply); err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	return reply, nil
}

var errOneShotTimeout = errors.New("one-shot timed out")

// awaitOneShot polls jobDir for the run's exit status until it is there,
// limit passes (errOneShotTimeout) or ctx ends. A poll that fails (the
// target briefly unreachable) is retried: the run goes on without us.
func (r *Router) awaitOneShot(ctx context.Context, exec targets.TargetExecutor, jobDir string, limit time.Duration) (int, error) {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(r.oneShotPoll)
	defer tick.Stop()
	check := `cat ` + shellQuote(jobDir+"/rc") + ` 2>/dev/null || true`
	for {
		out, err := exec.RunOnce(ctx, check)
		if err == nil {
			if s := strings.TrimSpace(out); s != "" {
				code, perr := strconv.Atoi(s)
				if perr != nil {
					return 0, fmt.Errorf("unexpected exit status %q", s)
				}
				return code, nil
			}
		} else if ctx.Err() == nil {
			r.logger.Debug("one-shot poll failed; retrying", "job", jobDir, "error", err)
		}
		select {
		case <-ctx.Done():
			return 0, context.Cause(ctx)
		case <-deadline.C:
			return 0, errOneShotTimeout
		case <-tick.C:
		}
	}
}

// stopOneShot stops a run that is being given up on, whatever ctx's
// state: TERM to its pid (timeout(1) passes it to the agent, and KILLs it
// oneShotKillAfter later), then, if the run hasn't ended within
// oneShotStopWait, KILL (review of #608: an agent that ignores TERM, on a
// target without timeout(1), would otherwise run on).
func (r *Router) stopOneShot(ctx context.Context, log *slog.Logger, exec targets.TargetExecutor, jobDir string) {
	if out, err := exec.RunOnce(context.WithoutCancel(ctx), oneShotStopScript(jobDir, oneShotStopWait)); err != nil {
		log.Warn("one-shot not confirmed stopped", "error", err)
	} else if strings.Contains(out, "loomux: killed") {
		log.Warn("one-shot ignored TERM; killed")
	} else if strings.Contains(out, "loomux: not stopped") {
		log.Warn("one-shot not stopped: its pid no longer names its process, or its identity wasn't recorded")
	}
}

// oneShotJobDir is where taskID's run keeps its files on exec's target:
// under the marker directory.
func (r *Router) oneShotJobDir(ctx context.Context, exec targets.TargetExecutor, taskID string) (string, error) {
	dir := r.markerDir
	if dir == "" {
		var err error
		if dir, err = completion.ResolveMarkerDir(ctx, exec, ""); err != nil {
			return "", err
		}
	}
	return dir + "/oneshot-" + taskID, nil
}

// abandonOneShot stops a run nobody will collect, if it runs, and removes
// its files, best effort, whatever ctx's state. It marks the run
// abandoned before it reads pid, and the start script checks the mark
// after it writes pid: so a start still running on the target when its
// call failed is stopped either here or by itself (review of #608,
// round 3). The directory and the mark stay, for that start to see.
func (r *Router) abandonOneShot(ctx context.Context, log *slog.Logger, exec targets.TargetExecutor, jobDir string) {
	d := shellQuote(jobDir)
	if _, err := exec.RunOnce(context.WithoutCancel(ctx), "mkdir -p "+d+" && : >"+d+"/abandoned"); err != nil {
		log.Warn("one-shot not marked abandoned", "error", err)
	}
	r.stopOneShot(ctx, log, exec, jobDir)
	if _, err := exec.RunOnce(context.WithoutCancel(ctx), "cd "+d+" && rm -f "+oneShotFiles); err != nil {
		log.Warn("one-shot files not removed", "error", err)
	}
}

// oneShotStopScript is stopOneShot's script: TERM, wait up to wait for rc,
// then KILL. It signals nothing once rc is there (the run has ended,
// and its pid may name another process by now: reconcile stops runs a
// previous loomuxd left), nor a pid whose process isn't the run's: its
// identity (oneShotIdentFunc) must match pidid, checked again before the
// KILL (review of #608).
func oneShotStopScript(jobDir string, wait time.Duration) string {
	d := shellQuote(jobDir)
	return "D=" + d + "\n" +
		`[ -e "$D/rc" ] && exit 0` + "\n" +
		`p=$(cat "$D/pid" 2>/dev/null)` + "\n" +
		`[ -n "$p" ] || exit 0` + "\n" +
		`want=$(cat "$D/pidid" 2>/dev/null)` + "\n" +
		oneShotIdentFunc +
		`ours() { [ -n "$want" ] && [ "$(loomux_ident "$p")" = "$want" ]; }` + "\n" +
		`if ! ours; then [ -e "$D/rc" ] || ! kill -0 "$p" 2>/dev/null || echo "loomux: not stopped: pid $p isn't the run's process"; exit 0; fi` + "\n" +
		`kill -TERM "$p" 2>/dev/null || exit 0` + "\n" +
		"i=0\n" +
		`while [ ! -e "$D/rc" ] && kill -0 "$p" 2>/dev/null; do` + "\n" +
		`  i=$((i+1)); [ "$i" -gt ` + strconv.Itoa(int(wait.Seconds())) + ` ] && { ours && kill -KILL "$p" 2>/dev/null && echo "loomux: killed"; exit 0; }` + "\n" +
		"  sleep 1\n" +
		"done\n"
}

// collectOneShot reads a finished run's stdout, bounded and redacted, and,
// when it failed, the end of its stderr, redacted. injected is what the
// run was started with: redacted too, since a credential rotated or
// deleted while it ran is no longer in the vault (review of #608).
func (r *Router) collectOneShot(ctx context.Context, exec targets.TargetExecutor, jobDir string, failed bool, injected map[string]string) (output, stderrTail string, err error) {
	redact := r.oneShotRedactor(ctx, injected)
	// Redacted before it is cut, never after: a secret the cut would split
	// no longer matches (review of #608).
	out, err := exec.RunOnce(ctx, `head -c `+strconv.Itoa(registry.MaxOneShotOutput+oneShotRedactMargin)+` `+shellQuote(jobDir+"/out"))
	if err != nil {
		return "", "", errors.New("could not read the one-shot's output on the target")
	}
	output = redact(out)
	cut := false
	if len(out) >= registry.MaxOneShotOutput+oneShotRedactMargin {
		// The read stopped at its limit, maybe inside a secret: its last
		// oneShotRedactMargin bytes were read only so a secret crossing
		// the bound still matches whole, and none of them is ever kept,
		// even when redaction shrank the rest below the bound (review of
		// #608). What redacting the first MaxOneShotOutput bytes alone
		// gives, up to where it differs from redacting the whole read,
		// is that: where a secret crosses the bound the two part at its
		// start, the one keeping its first part raw, the other a
		// placeholder.
		output = commonPrefix(redact(out[:registry.MaxOneShotOutput]), output)
		cut = true
	}
	if len(output) > registry.MaxOneShotOutput {
		output = output[:registry.MaxOneShotOutput]
		cut = true
	}
	output = withholdPartialKeys(output)
	if cut {
		output = trimPartialRune(output) + oneShotTruncatedNote
	}
	if failed {
		tail, err := exec.RunOnce(ctx, `tail -c `+strconv.Itoa(oneShotStderrTail+oneShotRedactMargin)+` `+shellQuote(jobDir+"/err")+` 2>/dev/null || true`)
		if err == nil {
			redacted := redact(tail)
			if len(tail) >= oneShotStderrTail+oneShotRedactMargin {
				// The same at the read's start, which may be inside a
				// secret: its first oneShotRedactMargin bytes are never
				// kept (review of #608).
				redacted = commonSuffix(redact(tail[oneShotRedactMargin:]), redacted)
			}
			// Withheld before the tail is cut: a cut could drop the BEGIN
			// marker of a key that is never closed and keep its body
			// (review of #608, rv-finish1219b round 1).
			redacted = withholdPartialKeys(trimPartialRuneStart(redacted))
			if len(redacted) > oneShotStderrTail {
				redacted = trimPartialRuneStart(redacted[len(redacted)-oneShotStderrTail:])
			}
			stderrTail = strings.TrimSpace(redacted)
		}
	}
	return output, stderrTail, nil
}

// oneShotRedactor returns the redaction of a run's output: the values the
// run was started with and every value in the vault now, matched in one
// pass, so that two that overlap in the text are removed together
// (LOOM-184's rule; redacting one set, then the other, left the part of a
// value past its overlap with one already replaced: review of #608,
// rv-finish1219b round 1), then the token patterns. A vault that can't be
// read withholds the text, as redactAllSecrets does.
func (r *Router) oneShotRedactor(ctx context.Context, injected map[string]string) func(string) string {
	creds, err := r.store.ListCredentials(ctx)
	if err != nil {
		return func(string) string { return unredactableNote }
	}
	values := make(map[string]string, len(injected)+len(creds))
	for name, v := range injected {
		values["run:"+name] = v
	}
	for _, c := range creds {
		values["vault:"+c.ID] = c.Value
	}
	return func(s string) string { return credentials.RedactPatterns(credentials.RedactValues(s, values)) }
}

// Private key markers. A whole key block is redacted by
// credentials.RedactPatterns; a marker left after redaction is one end of
// a block cut by a read's bound or never closed.
var (
	privateKeyBegin = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)
	privateKeyEnd   = regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)
)

// oneShotKeyWithheld stands for what withholdPartialKeys removes.
const oneShotKeyWithheld = "[withheld: part of a private key]"

// withholdPartialKeys removes from redacted text what may be the part of
// a private key the redaction couldn't match: a key's pattern has no
// length bound, so a block can start before a read's cut and end past its
// margin, and a run may print a key it never finishes (review of #608).
// An END marker left has its BEGIN outside the text: everything up to it
// goes. A BEGIN marker left is never closed: everything from it goes.
func withholdPartialKeys(s string) string {
	b := len(s)
	if loc := privateKeyBegin.FindStringIndex(s); loc != nil {
		b = loc[0]
	}
	e := 0
	if ends := privateKeyEnd.FindAllStringIndex(s[:b], -1); len(ends) > 0 {
		e = ends[len(ends)-1][1]
	}
	if e == 0 && b == len(s) {
		return s
	}
	out := s[e:b]
	if e > 0 {
		out = oneShotKeyWithheld + out
	}
	if b < len(s) {
		out += oneShotKeyWithheld
	}
	return out
}

// commonPrefix is the longest prefix a and b share.
func commonPrefix(a, b string) string {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return a[:i]
}

// commonSuffix is the longest suffix a and b share.
func commonSuffix(a, b string) string {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[len(a)-1-i] == b[len(b)-1-i] {
		i++
	}
	return a[len(a)-i:]
}

// trimPartialRuneStart drops the continuation bytes of a rune s begins in
// the middle of, if any.
func trimPartialRuneStart(s string) string {
	for i := 0; i < utf8.UTFMax-1 && s != "" && !utf8.RuneStart(s[0]); i++ {
		s = s[1:]
	}
	return s
}

// trimPartialRune drops a rune s was cut in the middle of, if any.
func trimPartialRune(s string) string {
	for i := 0; i < utf8.UTFMax-1 && s != ""; i++ {
		if r, size := utf8.DecodeLastRuneInString(s); r != utf8.RuneError || size != 1 {
			break
		}
		s = s[:len(s)-1]
	}
	return s
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return truncateRunes(strings.TrimSpace(s), 300)
}
