// Package targets defines the TargetExecutor interface — the mechanism
// that runs tmux operations against a registry.Target, either locally or
// over SSH. See design spec §1.
package targets

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Loomux/server/internal/metrics"
	"github.com/Loomux/server/registry"
)

// ErrUnreachable is returned when the target itself couldn't be reached
// (e.g. an SSH connection failure), as distinct from the requested tmux
// operation failing on an otherwise-reachable target.
var ErrUnreachable = errors.New("targets: target unreachable")

// DefaultTmuxSocket is the tmux server Loomux runs every session on
// (LOOM-93) unless an instance names its own: `tmux -L loomux`, never
// the user's default one, so the user's tmux config and plugins don't
// apply to agents, Loomux sessions don't show in their `tmux ls`, and
// the orphan sweep can only ever see Loomux's own sessions. Two Loomux
// instances driving the same target (test and production) each need
// their own, or each one's orphan sweep would reap the other's sessions:
// ExecutorOptions.TmuxSocket (LOOMUX_TMUX_SOCKET), per instance
// (LOOM-202), never process-wide.
const DefaultTmuxSocket = "loomux"

// tmuxSocketName is what a socket name may be: it goes into shell
// commands run on targets.
var tmuxSocketName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidTmuxSocket reports whether name can be a socket name.
func ValidTmuxSocket(name string) bool { return tmuxSocketName.MatchString(name) }

// tmuxSocketOrDefault is name, or DefaultTmuxSocket for "", refusing a
// name ValidTmuxSocket doesn't accept.
func tmuxSocketOrDefault(name string) (string, error) {
	if name == "" {
		return DefaultTmuxSocket, nil
	}
	if !ValidTmuxSocket(name) {
		return "", fmt.Errorf("targets: tmux socket name %q: letters, digits, '-' and '_' only", name)
	}
	return name, nil
}

// SessionPrefix starts the name of every session Loomux creates.
const SessionPrefix = "loomux-"

// MaxPasteBytes is the most text PasteText delivers in one go (LOOM-111):
// a message to an agent, with the context in front of it, is far below
// it; anything bigger belongs in a file the agent reads.
const MaxPasteBytes = 32 << 10

// ErrTextTooLarge is PasteText refusing text over MaxPasteBytes.
var ErrTextTooLarge = errors.New("targets: text too large to paste")

// pasteBuffer is the tmux buffer a paste into target goes through, named
// for it so concurrent pastes to different panes don't share one; -d
// deletes it once pasted.
func pasteBuffer(target string) string { return "loomux-paste-" + target }

// checkPaste vets text for PasteText: within MaxPasteBytes, and with
// every control character but newline and tab dropped. tmux before 3.5
// pastes an ESC verbatim, so an ESC[201~ in the text would end the
// bracketed paste early and the rest would reach the agent as typed keys
// (a CR submitting, an ESC answering a prompt): a message carries earlier
// agent output, which a repository's content can steer. C1 controls go
// too (0x9b is a one-byte CSI on some terminals), as do DEL, NUL and
// bytes that aren't UTF-8.
func checkPaste(text string) (string, error) {
	if len(text) > MaxPasteBytes {
		return "", fmt.Errorf("%w: %d bytes, the limit is %d", ErrTextTooLarge, len(text), MaxPasteBytes)
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f, r == utf8.RuneError:
			return -1
		}
		return r
	}, text), nil
}

// AttachCommand is the command a human runs on a target to attach to a
// Loomux session on socket, the instance's tmux socket.
func AttachCommand(socket, session string) string {
	return "tmux -L " + socket + " attach -t " + session
}

// ReadOnlyAttachCommand is AttachCommand for a person who only watches
// (LOOM-272): tmux's -r makes the client read-only, so nothing typed
// reaches the pane (the keys that detach still work).
func ReadOnlyAttachCommand(socket, session string) string {
	return "tmux -L " + socket + " attach -r -t " + session
}

// CapturePaneCommand prints a session's whole pane, its scrollback
// included, on a target: where a person reads back a line that has
// scrolled off — the sign-in screen's login URL in a narrow terminal
// (LOOM-317).
func CapturePaneCommand(socket, session string) string {
	return "tmux -L " + socket + " capture-pane -p -J -S - -t " + session
}

// detachClientsScript is DetachClients as one POSIX sh script on the
// target, run locally or over a single SSH round trip. Sessions are
// named exactly ("=name"): tmux otherwise takes a session that merely
// starts with the name once the named one is gone. tmux 3.x answers
// detach-client -s with an error when no client is attached at all, so
// the clients are looked for first.
//
// It fails closed: only tmux saying there is nothing there (no such
// session, no server, no socket file) counts as nothing to detach. Any
// other failure (tmux missing, a socket directory it refuses, a command
// that fails) is an error, and so is a detach that failed with clients
// still attached, so a hold never ends without its clients being gone.
func detachClientsScript(socket, session string) string {
	tmux := func(args ...string) string {
		return shellQuoteJoin(append([]string{"tmux", "-L", socket}, args...))
	}
	exact := "=" + session
	list := "c=$(" + tmux("list-clients", "-t", exact, "-F", "#{client_name}") + ") || exit\n"
	// The script reaches sh on its stdin, which nothing in it may read
	// (as RunOnce's).
	return "{\n" +
		"if ! out=$(" + tmux("has-session", "-t", exact) + " 2>&1); then\n" +
		"  case $out in\n" +
		"  *\"can't find session\"*|*\"no server running\"*|*\"error connecting to\"*\"(No such file or directory)\"*) exit 0 ;;\n" +
		"  esac\n" +
		"  printf '%s\\n' \"$out\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		list +
		"[ -n \"$c\" ] || exit 0\n" +
		tmux("detach-client", "-s", exact) + " && exit 0\n" +
		list +
		"[ -z \"$c\" ]\n" +
		"} </dev/null\n"
}

// TargetExecutor runs tmux operations against a single target. session and
// target parameters are plain tmux target-spec strings (a session name, or
// "session:window.pane") — this package doesn't model window/pane
// semantics beyond that; that belongs to the orchestrator.
type TargetExecutor interface {
	// TmuxSocket is the tmux socket every operation uses: the one a raw
	// tmux command through RunOnce must name too (LOOM-202).
	TmuxSocket() string

	// NewSession creates a new detached tmux session. dir may be empty to
	// use the default working directory; command may be empty to start
	// the pane's default shell. A non-empty command is POSIX sh, run as
	// `sh -c command` whatever the target's default or login shell is. The session's pane is kept after its
	// command exits (tmux remain-on-exit, LOOM-71) so that an agent CLI
	// that dies at once still leaves its last output and exit status
	// readable — see PaneExited. Whoever owns the session is
	// responsible for killing it.
	NewSession(ctx context.Context, session, dir, command string) error

	// NewSessionSize is NewSession in a pane of cols by rows instead of
	// the default 220x50. A person attaching from a terminal narrower
	// than the pane shrinks it, and tmux moves the lines that no longer
	// fit off the top into its scrollback — so a session whose first
	// screen must stay readable, the agent sign-in's login URL, is
	// created narrow and only ever grows on attach (LOOM-317).
	NewSessionSize(ctx context.Context, session, dir, command string, cols, rows int) error

	// PaneExited reports whether target's pane process has exited: nil
	// while it is still running, otherwise its exit status and final
	// output (see PaneExit).
	PaneExited(ctx context.Context, target string) (*PaneExit, error)

	// HasSession reports whether a session with the given name currently
	// exists. A nonexistent session is a normal (false, nil) result, not
	// an error.
	HasSession(ctx context.Context, session string) (bool, error)

	// SendKeys sends keys literally to target, optionally followed by
	// Enter.
	SendKeys(ctx context.Context, target, keys string, enter bool) error

	// PasteText delivers text to target as one bracketed paste (tmux
	// load-buffer + paste-buffer -p), optionally followed by Enter
	// (LOOM-111). A multi-line message so arrives whole, as if pasted by
	// a human, instead of each newline pressing Enter in the agent's
	// input; an app that didn't ask for bracketed paste gets the plain
	// text. Text over MaxPasteBytes is refused with ErrTextTooLarge.
	PasteText(ctx context.Context, target, text string, enter bool) error

	// SendKey sends one key by its tmux name (e.g. "Escape", "C-c") to
	// target — not typed text (LOOM-117: interrupting an agent).
	SendKey(ctx context.Context, target, key string) error

	// CapturePane returns the current visible contents of target's pane.
	CapturePane(ctx context.Context, target string) (string, error)

	// KillSession terminates the named session.
	KillSession(ctx context.Context, session string) error

	// DetachClients detaches every tmux client attached to the named
	// session (tmux detach-client -s), matched by its exact name, on the
	// executor's socket (LOOM-265): what ends a person's attach once
	// their hold on the task has ended. The session keeps running. No
	// such session, no tmux server, or no client attached is nothing to
	// do, not an error.
	DetachClients(ctx context.Context, session string) error

	// Close releases any resources held by the executor (e.g. an SSH
	// connection multiplexing master).
	Close() error

	// FileExists reports whether path exists on the target's
	// filesystem — a lightweight existence check, not a content read
	// (content was never the completion-detection signal; existence
	// is — see the completion package's MarkerWatcher).
	FileExists(ctx context.Context, path string) (bool, error)

	// RemoveFile best-effort removes path from the target's
	// filesystem.
	RemoveFile(ctx context.Context, path string) error

	// RunOnce runs command once, non-interactively, as POSIX sh (whatever
	// the target's login shell is), and returns its combined
	// stdout+stderr. Distinct from NewSession/SendKeys/
	// CapturePane's long-running interactive tmux pane — this is a
	// one-shot command whose output is read straight back, e.g. a
	// version-check command like "claude --version" (design spec §10
	// axis 3, router.VersionCheck).
	RunOnce(ctx context.Context, command string) (string, error)
}

// PaneExit describes a pane whose process has exited (LOOM-71).
type PaneExit struct {
	// Status is the process's exit status, or -1 if it has none: killed
	// by Signal, or (Signal "") tmux never recorded one.
	Status int
	// Signal is the signal that killed the process as tmux names it: a
	// number on Linux ("9"), a name on macOS and the BSDs ("kill"); ""
	// if none or unknown.
	Signal string
	// Output is the pane's contents including its scrollback — a command
	// that exits at once has its output scrolled off the visible screen
	// when tmux writes its "Pane is dead" line — with that line and
	// trailing blank lines removed. Bounded by the pane's history-limit.
	Output string
}

// Describe says how the process ended: "exit 3", "killed by signal 9",
// or that tmux never recorded a status.
func (e *PaneExit) Describe() string {
	switch {
	case e.Status >= 0:
		return fmt.Sprintf("exit %d", e.Status)
	case e.Signal != "":
		return "killed by signal " + e.Signal
	default:
		return "an exit status tmux never recorded"
	}
}

// NewExecutor constructs the TargetExecutor appropriate for t.Kind, with
// no metrics, pins written under the default directory, local targets on,
// managed SSH off and the default tmux socket; an app uses
// NewExecutorWith.
func NewExecutor(t *registry.Target) (TargetExecutor, error) {
	return NewExecutorWith(t, ExecutorOptions{})
}

// ExecutorOptions are what one app instance's executors share (LOOM-197,
// LOOM-199, LOOM-202: per instance, never process-wide, so two in one
// process stay apart). The zero value is NewExecutor's defaults.
type ExecutorOptions struct {
	// TmuxSocket is the tmux socket the instance's sessions run on
	// (LOOMUX_TMUX_SOCKET); empty is DefaultTmuxSocket.
	TmuxSocket string
	// KnownHostsDir is where pinned targets' known_hosts files are
	// written (the data volume, beside the database); empty is
	// defaultKnownHostsDir().
	KnownHostsDir string
	// Metrics, when set, instruments every call (LOOM-103).
	Metrics *metrics.Metrics
	// Managed is how managed targets are reached (LOOM-138); nil turns
	// them off (they then fail to connect, saying so).
	Managed *ManagedSSH
	// LocalTargetsOff refuses local targets (LOOM-141). A local target's
	// agents run as loomuxd's own user on loomuxd's own machine: whatever
	// they run can read loomuxd's database (and with it the vault), its
	// SSH keys and its process environment. That's only acceptable where
	// the person running loomuxd means it, so the container image turns
	// them off (LOOMUX_LOCAL_TARGETS=off) and a bare binary leaves them on.
	LocalTargetsOff bool
}

// NewExecutorWith constructs the TargetExecutor appropriate for t.Kind
// with o.
func NewExecutorWith(t *registry.Target, o ExecutorOptions) (TargetExecutor, error) {
	met := o.Metrics
	knownHostsDir := o.KnownHostsDir
	if knownHostsDir == "" {
		knownHostsDir = defaultKnownHostsDir()
	}
	socket, err := tmuxSocketOrDefault(o.TmuxSocket)
	if err != nil {
		return nil, err
	}
	switch t.Kind {
	case registry.TargetKindLocal:
		if o.LocalTargetsOff {
			return nil, ErrLocalTargetsOff
		}
		return newMetricsExecutor(&LocalExecutor{socket: socket}, met, string(t.Kind), t.Name), nil
	case registry.TargetKindRemote:
		opts, err := remoteOptions(t, knownHostsDir, o.Managed)
		if err != nil {
			return nil, err
		}
		opts = append(opts, WithTmuxSocket(socket))
		return newMetricsExecutor(NewRemoteExecutor(t.Host, t.User, opts...), met, string(t.Kind), t.Name), nil
	default:
		return nil, fmt.Errorf("targets: unknown target kind %q", t.Kind)
	}
}

// The size a session's window is created at (LOOM-91). A person who
// attaches resizes it to their own terminal.
const (
	sessionWidth  = 220
	sessionHeight = 50
)

// newSessionArgs is the tmux argument list NewSession runs, shared by the
// local and remote executors. remain-on-exit is set in the same tmux
// invocation, after new-session: tmux runs a client's command list to
// completion before servicing the new pane's process exiting, so even a
// command that dies instantly (an agent CLI that isn't installed) can't
// take its session down before the option is in place (LOOM-71).
func newSessionArgs(session, dir, command string) []string {
	return newSessionArgsSize(session, dir, command, sessionWidth, sessionHeight)
}

// newSessionArgsSize is newSessionArgs at cols by rows.
func newSessionArgsSize(session, dir, command string, cols, rows int) []string {
	// Sized (LOOM-91): a detached session is otherwise tmux's default
	// 80x24, and an agent's TUI wraps and truncates its answer to fit.
	// NewSessionSize passes the size a caller pinned (LOOM-317).
	args := []string{"new-session", "-d", "-s", session,
		"-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows)}
	if dir != "" {
		args = append(args, "-c", dir)
	}
	if command != "" {
		// argv form: tmux execs `sh -c <command>` directly. Given a single
		// string it would instead hand it to the target's default-shell,
		// which may be fish or anything else — and command is POSIX sh,
		// quoted for POSIX sh (credentials.ShellEnvPrefix, the probe
		// script…), so a non-POSIX shell re-parsing it could run what was
		// meant to be quoted data (LOOM-90 review).
		args = append(args, "sh", "-c", command)
	}
	return append(args, ";", "set-option", "-w", "-t", session, "remain-on-exit", "on")
}

// paneDeadArgs/parsePaneDead are PaneExited's tmux query and its parse:
// "<pane_dead> <pane_dead_status> <pane_dead_signal>", e.g. "0  " for a
// live pane, "1 127 " for an exited one, "1  9" for one killed by a
// signal (no exit status). "1  " is a pane whose pty has closed but whose
// process tmux hasn't reaped yet: it marks the pane dead first and fills
// in the status a moment later, so neither is known yet (statusPending).
// A tmux without pane_dead_signal (before 3.3) reports a signal death
// the same way; paneExited stops waiting and reports -1.
func paneDeadArgs(target string) []string {
	return []string{"display-message", "-p", "-t", target, "#{pane_dead} #{pane_dead_status} #{pane_dead_signal}"}
}

// reapArgs has the tmux server reap its exited children, recording a
// dead pane's exit status: it sends the server a SIGCHLD, which is what
// tmux reaps on. run-shell runs its command with /bin/sh whatever the
// target's default-shell, and expands #{pid} to the server's pid.
func reapArgs() []string {
	return []string{"run-shell", "kill -CHLD #{pid}"}
}

// statusPending is parsePaneDead's status for a dead pane whose exit
// status tmux hasn't recorded yet.
const statusPending = -2

// parsePaneDead reads paneDeadArgs' output: whether the pane is dead,
// its exit status (-1 if killed by a signal, statusPending if not known
// yet) and the signal as tmux printed it ("" if none).
func parsePaneDead(out string) (exited bool, status int, signal string, err error) {
	fields := strings.Split(strings.TrimRight(out, "\n"), " ")
	for len(fields) < 3 {
		fields = append(fields, "")
	}
	dead, code, sig := strings.TrimSpace(fields[0]), strings.TrimSpace(fields[1]), strings.TrimSpace(fields[2])
	switch dead {
	case "0":
		return false, 0, "", nil
	case "1":
		if code == "" {
			if sig == "" {
				return true, statusPending, "", nil
			}
			return true, -1, sig, nil
		}
		n, err := strconv.Atoi(code)
		if err != nil {
			return false, 0, "", fmt.Errorf("targets: pane exit status: unparseable status %q", code)
		}
		return true, n, "", nil
	default:
		return false, 0, "", fmt.Errorf("targets: pane exit status: unexpected tmux output %q", out)
	}
}

// captureArgs captures target's visible pane. -J joins lines tmux
// wrapped at the pane's width (LOOM-157): a secret wrapped across two
// lines would otherwise reach redaction in pieces, neither matching.
func captureArgs(target string) []string {
	return []string{"capture-pane", "-p", "-J", "-t", target}
}

// paneHistoryArgs captures target's pane from the start of its
// scrollback.
func paneHistoryArgs(target string) []string {
	return []string{"capture-pane", "-p", "-J", "-S", "-", "-t", target}
}

// trimDeadPaneOutput drops tmux's own trailing "Pane is dead (...)" line
// and the blank lines around it.
func trimDeadPaneOutput(captured string) string {
	lines := strings.Split(strings.TrimRight(captured, " \t\n"), "\n")
	if n := len(lines); n > 0 && strings.HasPrefix(lines[n-1], "Pane is dead") {
		lines = lines[:n-1]
	}
	return strings.TrimRight(strings.Join(lines, "\n"), " \t\n")
}

// paneExited is PaneExited for either executor, given its tmux runner.
// A pane started with WrapExitStatus ends with that marker line, which is
// where its status comes from (LOOM-136): at once, and right however late
// tmux reaps the process. tmux's own status is the fallback, for a shell
// that was itself killed.
func paneExited(ctx context.Context, run func(context.Context, ...string) (string, error), target string) (*PaneExit, error) {
	out, err := run(ctx, paneDeadArgs(target)...)
	if err != nil {
		return nil, err
	}
	exited, status, signal, err := parsePaneDead(out)
	if err != nil || !exited {
		return nil, err
	}
	output, err := deadPaneOutput(ctx, run, target)
	if err != nil {
		return nil, err
	}
	if s, rest, ok := exitMarker(output); ok {
		return &PaneExit{Status: s, Signal: signal, Output: rest}, nil
	}
	// No marker, dead but not yet reaped: ask again until tmux has the
	// status, or the marker shows up in a later capture. Read as "killed
	// by a signal" it would fail a recipe that exited 0. tmux reaps on its
	// own event loop, which a busy server (many sessions, a loaded host)
	// can run late: allow it statusPendingWait.
	//
	// Waiting alone isn't enough: tmux can miss the SIGCHLD of a command
	// that exits the instant its pane starts (an agent CLI that isn't
	// installed), and it only reaps when a SIGCHLD arrives. Its process
	// then stays a zombie, and the status unrecorded, until some other
	// child of the server happens to exit — on a quiet server, never
	// (LOOM-181). So each round also tells the server to reap.
	for waited := time.Duration(0); status == statusPending; waited += deadPaneRecaptureDelay {
		if waited >= statusPendingWait {
			status = -1
			break
		}
		if _, err := run(ctx, reapArgs()...); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(deadPaneRecaptureDelay):
		}
		if out, err = run(ctx, paneDeadArgs(target)...); err != nil {
			return nil, err
		}
		if _, status, signal, err = parsePaneDead(out); err != nil {
			return nil, err
		}
		captured, err := run(ctx, paneHistoryArgs(target)...)
		if err != nil {
			return nil, err
		}
		// The output too may have been read late (deadPaneOutput gave up
		// on it): keep the latest.
		if latest := trimDeadPaneOutput(captured); latest != "" {
			output = latest
		}
		if s, rest, ok := exitMarker(output); ok {
			return &PaneExit{Status: s, Signal: signal, Output: rest}, nil
		}
	}
	return &PaneExit{Status: status, Signal: signal, Output: output}, nil
}

// deadPaneOutput captures a dead pane's output. tmux can mark a pane
// dead before it has read the process's last output from the pty: a
// capture taken right then has nothing but the "Pane is dead" line, and
// the failure would be reported without its reason. So it captures again,
// briefly, until the output shows up.
func deadPaneOutput(ctx context.Context, run func(context.Context, ...string) (string, error), target string) (string, error) {
	for i := 0; ; i++ {
		captured, err := run(ctx, paneHistoryArgs(target)...)
		if err != nil {
			return "", err
		}
		output := trimDeadPaneOutput(captured)
		if output != "" || i >= deadPaneRecaptures {
			return output, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(deadPaneRecaptureDelay):
		}
	}
}

// exitStatusMarker is the line WrapExitStatus prints last: "[loomux:exit=N]".
var exitStatusMarker = regexp.MustCompile(`(?m)\n?^\[loomux:exit=(\d+)\]\s*\z`)

// WrapExitStatus is the pane command for command (LOOM-136): command runs
// in a subshell, so its own `exit` ends only that, and the pane then
// prints its status as a marker line and exits with it. PaneExited reads
// the status from that line.
//
// The wrapping shells share the process group with command (a
// non-interactive shell has no job control), so a C-c typed into the
// pane reaches them too; dash and busybox ash would then die and take the
// marker, or the pane, with them. `trap :` makes them carry on. It's a
// handler, not an ignore: the subshell and anything it execs reset it to
// the default, so command's own SIGINT and SIGQUIT behaviour is unchanged.
//
// The pane then waits for tmux to show the marker before it exits
// (LOOM-198). tmux 3.4 and 3.5 close a pane's pty as soon as they reap
// its process, dropping what they hadn't read from it yet: under load,
// the command's last output (why an agent CLI didn't start) and the
// marker with it. The pane's output is read in order, so once the marker
// shows, everything before it has been read. The wait asks tmux about
// the pane itself ($TMUX_PANE), every 100ms up to awaitMarkerTries
// times, and stops at once if tmux can't say: no pane, no tmux, a failed
// capture, or a sleep that won't take a fraction.
func WrapExitStatus(command string) string {
	return "trap : INT QUIT\n(\n" + command + "\n)\n__loomux_s=$?\nprintf '\\n[loomux:exit=%d]\\n' \"$__loomux_s\"\n" +
		awaitMarker() + "exit \"$__loomux_s\""
}

// awaitMarkerTries bounds WrapExitStatus's wait for tmux to show the
// marker: 50 tries, 100ms apart, is 5s.
var awaitMarkerTries = 50

// awaitMarker is WrapExitStatus's wait for tmux to show the marker.
func awaitMarker() string {
	return `if [ -n "${TMUX_PANE:-}" ] && command -v tmux >/dev/null 2>&1; then
__loomux_i=0
while [ "$__loomux_i" -lt ` + strconv.Itoa(awaitMarkerTries) + ` ] && __loomux_p=$(tmux capture-pane -p -J -t "$TMUX_PANE" 2>/dev/null); do
case "$__loomux_p" in *"[loomux:exit=$__loomux_s]"*) break ;; esac
sleep 0.1 2>/dev/null || break
__loomux_i=$((__loomux_i + 1))
done
fi
`
}

// exitMarker finds WrapExitStatus's marker as output's last line: the
// status, and output without it. A marker anywhere else is the command's
// own text.
func exitMarker(output string) (status int, rest string, ok bool) {
	m := exitStatusMarker.FindStringSubmatchIndex(output)
	if m == nil {
		return 0, output, false
	}
	n, err := strconv.Atoi(output[m[2]:m[3]])
	if err != nil {
		return 0, output, false
	}
	return n, strings.TrimRight(output[:m[0]], " \t\n"), true
}

// How long paneExited waits for a dead pane's last output: up to
// deadPaneRecaptures more captures, deadPaneRecaptureDelay apart. A
// process that printed nothing costs that once. statusPendingWait bounds
// the wait for tmux to record the exit status.
var (
	deadPaneRecaptures     = 10
	deadPaneRecaptureDelay = 100 * time.Millisecond
	statusPendingWait      = 5 * time.Second
)

// newSession is NewSession for either executor, given its tmux runner.
// tmux stops its server when the last session closes, and a new-session
// racing that shutdown fails with "server exited unexpectedly": nothing
// was created, so it's tried once more, which starts a fresh server.
func newSession(ctx context.Context, run func(context.Context, ...string) (string, error), session, dir, command string) error {
	return newSessionSize(ctx, run, session, dir, command, sessionWidth, sessionHeight)
}

// newSessionSize is newSession with the pane's size pinned.
func newSessionSize(ctx context.Context, run func(context.Context, ...string) (string, error), session, dir, command string, cols, rows int) error {
	args := newSessionArgsSize(session, dir, command, cols, rows)
	_, err := run(ctx, args...)
	if err == nil || !strings.Contains(err.Error(), "server exited unexpectedly") {
		return err
	}
	select {
	case <-ctx.Done():
		return err
	case <-time.After(50 * time.Millisecond):
	}
	_, err = run(ctx, args...)
	return err
}
