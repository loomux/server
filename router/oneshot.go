package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
// (completion.ResolveMarkerDir, 0700): out (stdout), err (stderr), pid
// and rc (the exit status, written last, by rename).

// OneShotArgs is how an agent type's CLI runs one prompt headless and
// prints its reply on stdout (LOOM-351). The prompt follows "--" as one
// argument.
type OneShotArgs struct {
	// Args follow LaunchTemplate and select the headless form, e.g.
	// Claude Code's ["-p", "--output-format", "text"] or Codex's ["exec"].
	Args []string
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

func (at AgentType) oneShotPermissionArgs(mode string) []string {
	if args, ok := at.OneShot.PermissionModes[mode]; ok && mode != "" {
		return args
	}
	return at.OneShot.PermissionArgs
}

// oneShotCommand is the headless invocation: LaunchTemplate, the one-shot
// args, its permission args for permissionMode, flags (a persona's and a
// pin's, launchFlags), then "--" and the prompt, each shell-quoted. No
// completion hook: the process exiting is the signal.
func (at AgentType) oneShotCommand(prompt, permissionMode string, flags []string) string {
	args := append([]string{}, at.OneShot.Args...)
	args = append(args, at.oneShotPermissionArgs(permissionMode)...)
	args = append(args, flags...)
	args = append(args, "--", prompt)
	var b strings.Builder
	b.WriteString(at.LaunchTemplate)
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(shellQuote(arg))
	}
	return b.String()
}

// oneShotStartScript starts command detached in dir with stdin closed, its
// stdout and stderr to files in jobDir, under the target's timeout(1)
// when it has one, and returns at once. rc is written last, by rename,
// with the exit status; pid is the process to signal to stop it (timeout,
// which passes the signal on, or the agent itself).
func oneShotStartScript(jobDir, dir, command string, limit time.Duration) string {
	d := shellQuote(jobDir)
	secs := strconv.Itoa(int(limit.Seconds()))
	kill := strconv.Itoa(int(oneShotKillAfter.Seconds()))
	return "umask 077\n" +
		"D=" + d + "\n" +
		`mkdir -p "$D" || exit 1` + "\n" +
		"cd " + shellQuote(dir) + " || exit 1\n" +
		"T=\n" +
		`if command -v timeout >/dev/null 2>&1; then T="timeout -k ` + kill + " " + secs + `"; fi` + "\n" +
		"(\n" +
		"  " + command + ` </dev/null >"$D/out" 2>"$D/err" &` + "\n" +
		`  echo $! >"$D/pid"` + "\n" +
		"  wait $!\n" +
		`  echo $? >"$D/rc.tmp" && mv -f "$D/rc.tmp" "$D/rc"` + "\n" +
		`) </dev/null >/dev/null 2>&1 &` + "\n"
}

// oneShotPrefix puts $T (timeout(1), when the target has it) in front of
// the agent's command, after its environment: credentials sourced from
// the env file and the env assignments, which then reach the agent
// through timeout.
func oneShotPrefix(envFileSource, envPrefix, launch string) string {
	return envFileSource + envPrefix + "$T " + launch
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
	persona := launchRequestFrom(ctx).persona
	if err := r.checkPersonaEarly(ctx, ws, entry, agentType, persona); err != nil {
		return "", err
	}
	resolvedPath, secrets, err := r.agentPreflight(ctx, ws, entry, agentType)
	if err != nil {
		return "", err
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
	dir := r.markerDir
	if dir == "" {
		if dir, err = completion.ResolveMarkerDir(ctx, exec, ""); err != nil {
			return "", fmt.Errorf("router: dispatch: %w", err)
		}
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
		return "", err
	}
	launch := withResolvedBinary(entry.oneShotCommand(prompt, target.PermissionMode, flags), entry.Binary, resolvedPath)

	task, err := r.orch.StartOneShot(ctx, workspaceID, conversationID, agentType, id,
		orchestrator.WithAgentArgs(pin), orchestrator.WithPersona(persona))
	if task != nil {
		taskID = task.ID
	}
	if err != nil {
		return "", fmt.Errorf("router: dispatch: launch: %w", err)
	}
	log = log.With("task_id", task.ID)
	jobDir := dir + "/oneshot-" + task.ID
	limit := r.oneShotTimeout

	// Started: the agent sources the env file and deletes it itself.
	if out, err := exec.RunOnce(ctx, oneShotStartScript(jobDir, ws.Path, oneShotPrefix(env.source, envPrefix, launch), limit+oneShotKillAfter)); err != nil {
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
	output, stderrTail, err := r.collectOneShot(ctx, exec, jobDir, exitCode != 0)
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

// stopOneShot signals a run that is being given up on, best effort: TERM
// to its pid (timeout(1) passes it to the agent), whatever ctx's state.
func (r *Router) stopOneShot(ctx context.Context, log *slog.Logger, exec targets.TargetExecutor, jobDir string) {
	pid := shellQuote(jobDir + "/pid")
	script := `p=$(cat ` + pid + ` 2>/dev/null) && [ -n "$p" ] && kill -TERM "$p" 2>/dev/null; true`
	if _, err := exec.RunOnce(context.WithoutCancel(ctx), script); err != nil {
		log.Warn("one-shot not stopped; its own timeout will", "error", err)
	}
}

// collectOneShot reads a finished run's stdout, bounded and redacted, and,
// when it failed, the end of its stderr, redacted.
func (r *Router) collectOneShot(ctx context.Context, exec targets.TargetExecutor, jobDir string, failed bool) (output, stderrTail string, err error) {
	out, err := exec.RunOnce(ctx, `head -c `+strconv.Itoa(registry.MaxOneShotOutput+1)+` `+shellQuote(jobDir+"/out"))
	if err != nil {
		return "", "", errors.New("could not read the one-shot's output on the target")
	}
	truncated := len(out) > registry.MaxOneShotOutput
	if truncated {
		out = trimPartialRune(out[:registry.MaxOneShotOutput])
	}
	output = r.redactAllSecrets(ctx, out)
	if truncated {
		output += oneShotTruncatedNote
	}
	if failed {
		tail, err := exec.RunOnce(ctx, `tail -c `+strconv.Itoa(oneShotStderrTail)+` `+shellQuote(jobDir+"/err")+` 2>/dev/null || true`)
		if err == nil {
			stderrTail = r.redactAllSecrets(ctx, strings.TrimSpace(tail))
		}
	}
	return output, stderrTail, nil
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
