package targets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultConnectTimeout = "10s"
	defaultControlPersist = "10m"
	// A half-dead connection (the Tailscale sidecar restarted, a target
	// went away) is noticed after ServerAliveInterval*ServerAliveCountMax
	// = 45s of silence instead of hanging (LOOM-84).
	serverAliveInterval = "15"
	serverAliveCountMax = "3"
	// defaultOpTimeout bounds every ssh operation, and defaultRunOnceTimeout
	// a one-shot command (a version probe, a pre-trust script), which may
	// take longer (LOOM-84).
	defaultOpTimeout      = 30 * time.Second
	defaultRunOnceTimeout = 2 * time.Minute
	// maxConcurrentOps caps the ssh operations in flight per target: they
	// share one ControlMaster, and sshd refuses sessions past its
	// MaxSessions (10 by default) on one connection (LOOM-84).
	maxConcurrentOps = 6
)

// opSlots holds, per ControlMaster path (one per target), the semaphore
// bounding concurrent ssh operations on it. Shared by every
// RemoteExecutor for that target, whichever code made it.
var opSlots sync.Map // controlPath -> chan struct{}

func slotsFor(controlPath string) chan struct{} {
	v, _ := opSlots.LoadOrStore(controlPath, make(chan struct{}, maxConcurrentOps))
	return v.(chan struct{})
}

// RemoteExecutor runs tmux operations over SSH, using connection
// multiplexing (ControlMaster/ControlPersist) so repeated operations
// against the same target reuse one connection instead of paying a fresh
// handshake each time. Every operation shells out to the real ssh binary
// per the design spec's v1 approach.
type RemoteExecutor struct {
	host string
	user string

	port           int    // 0 means "let ssh/its config decide"
	identityFile   string // "" means "let ssh/its config decide"
	connectTimeout string
	controlPersist string
	controlPath    string
	extraArgs      []string
	opTimeout      time.Duration
	runOnceTimeout time.Duration

	// sshConfig, when set, is the config file ssh reads instead of the
	// user's: /dev/null for a managed target (LOOM-138).
	sshConfig string
	// controlTag tells this way of reaching user@host:port apart from
	// others in the ControlMaster path (LOOM-138).
	controlTag string
	// socket is the tmux socket on the target (LOOM-202).
	socket string
}

// RemoteOption configures a RemoteExecutor. Production's NewExecutor
// passes none of these — they exist for tests to point at a non-standard
// host/port/identity (e.g. a loopback sshtest server) without needing
// fields on registry.Target that production connectivity doesn't need
// (real targets are expected to resolve via the user's own ~/.ssh/config,
// matching the design spec's "ssh host-b"-style convention).
type RemoteOption func(*RemoteExecutor)

func WithPort(port int) RemoteOption {
	return func(e *RemoteExecutor) { e.port = port }
}

func WithIdentityFile(path string) RemoteOption {
	return func(e *RemoteExecutor) { e.identityFile = path }
}

func WithConnectTimeout(timeout string) RemoteOption {
	return func(e *RemoteExecutor) { e.connectTimeout = timeout }
}

// WithOpTimeout overrides the per-operation deadline (LOOM-84) for
// every operation but RunOnce.
func WithOpTimeout(d time.Duration) RemoteOption {
	return func(e *RemoteExecutor) { e.opTimeout = d }
}

// WithExtraSSHArgs appends raw arguments to every ssh invocation,
// inserted before the destination — an escape hatch tests use for
// StrictHostKeyChecking=no and a scratch UserKnownHostsFile against a
// freshly generated, otherwise-unknown host key.
func WithExtraSSHArgs(args ...string) RemoteOption {
	return func(e *RemoteExecutor) { e.extraArgs = append(e.extraArgs, args...) }
}

// WithTmuxSocket runs every tmux command on the target with -L name
// instead of DefaultTmuxSocket (LOOM-202); empty keeps the default.
// NewExecutorWith passes the instance's, checked with ValidTmuxSocket.
func WithTmuxSocket(name string) RemoteOption {
	return func(e *RemoteExecutor) {
		if name != "" {
			e.socket = name
		}
	}
}

// NewRemoteExecutor constructs a RemoteExecutor for the given host/user.
func NewRemoteExecutor(host, user string, opts ...RemoteOption) *RemoteExecutor {
	e := &RemoteExecutor{
		host:           host,
		user:           user,
		connectTimeout: defaultConnectTimeout,
		controlPersist: defaultControlPersist,
		opTimeout:      defaultOpTimeout,
		runOnceTimeout: defaultRunOnceTimeout,
		socket:         DefaultTmuxSocket,
	}
	for _, opt := range opts {
		opt(e)
	}
	e.controlPath = controlPathFor(host, user, e.port, e.controlTag)
	return e
}

// controlPathOption is the ControlPath option for ssh, which expands
// %-tokens in it: a "%" in the socket name (a link-local host's zone id,
// LOOM-188) is escaped as "%%".
func (e *RemoteExecutor) controlPathOption() string {
	return "ControlPath=" + strings.ReplaceAll(e.controlPath, "%", "%%")
}

func controlPathFor(host, user string, port int, tag string) string {
	dir := filepath.Join(os.TempDir(), "loomux", "ssh-cm")
	name := fmt.Sprintf("cm-%s-%s-%d.sock", sanitizeForFilename(user), sanitizeForFilename(host), port)
	if tag != "" {
		// A managed target (LOOM-138): a digest, so a long host name
		// can't push the path past what a unix socket allows.
		sum := sha256.Sum256([]byte(user + "@" + host + ":" + strconv.Itoa(port) + "/" + tag))
		name = "cm-m-" + hex.EncodeToString(sum[:12]) + ".sock"
	}
	return filepath.Join(dir, name)
}

// ensureControlDir makes dir, where ControlMaster sockets live, and its
// parent private directories of loomuxd's own (LOOM-166). The path is a
// predictable one in the shared temp dir: another local user who made
// either first, or put a symlink there, could plant a socket that ssh
// would take for the master and send every command through. Either
// level that is a symlink, not a directory or someone else's is
// refused; each is made 0700.
func ensureControlDir(dir string) error {
	if err := ensurePrivateDir(filepath.Dir(dir), "control socket parent dir"); err != nil {
		return err
	}
	return ensurePrivateDir(dir, "control socket dir")
}

func sanitizeForFilename(s string) string {
	return strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(s)
}

// destination is user@host, always passed after "--": a user or host
// starting with "-" must never be read as an ssh option (-oProxyCommand=
// runs a command on the Loomux server). Target.Validate refuses those on
// write; "--" covers anything stored before it did.
func (e *RemoteExecutor) destination() string {
	return e.user + "@" + e.host
}

// baseArgs are the flags shared by every ssh invocation: never prompt
// interactively and fail fast on an unreachable target (design spec's
// error-handling principle — "never a silent hang"), plus the
// multiplexing this ticket requires.
func (e *RemoteExecutor) baseArgs() []string {
	args := append(e.configArgs(),
		"-o", "BatchMode=yes",
		// ssh's own warnings (a new known host, workhost's post-quantum key
		// exchange notice) would otherwise land in RunOnce's output.
		"-o", "LogLevel=ERROR",
		"-o", "ConnectTimeout="+e.connectTimeout,
		"-o", "ServerAliveInterval="+serverAliveInterval,
		"-o", "ServerAliveCountMax="+serverAliveCountMax,
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist="+e.controlPersist,
		"-o", e.controlPathOption(),
	)
	if e.port != 0 {
		args = append(args, "-p", strconv.Itoa(e.port))
	}
	if e.identityFile != "" {
		args = append(args, "-i", e.identityFile)
	}
	args = append(args, e.extraArgs...)
	return args
}

// configArgs selects the ssh config file, if this executor has one of
// its own; first on every command line.
func (e *RemoteExecutor) configArgs() []string {
	if e.sshConfig == "" {
		return nil
	}
	return []string{"-F", e.sshConfig}
}

// sshExec runs a raw (already POSIX-shell-quoted) remote command string over
// SSH with this executor's standard flags (BatchMode/ConnectTimeout/
// ControlMaster/etc). err is non-nil only for a genuine SSH-level
// failure — exit 255 (ssh's own signal for a connection-level failure)
// maps to an UnreachableError classed from ssh's stderr (LOOM-85), or ssh
// itself failing to start. Otherwise
// callers interpret exitCode themselves: run() treats non-zero as a
// tmux-command failure, FileExists treats test's own 0/1 convention as
// true/false, RemoveFile treats non-zero as an unexpected rm -f
// failure. Shared by run() and the file-existence/cleanup methods so
// none of them duplicate this SSH-invocation boilerplate.
//
// Each call holds one of the target's operation slots (LOOM-84) and is
// bounded by timeout: an operation that outlives it fails as
// ErrUnreachable, since a target that doesn't answer in time is, for
// the caller, unreachable.
func (e *RemoteExecutor) sshExec(ctx context.Context, remoteCmd string) (stdout, stderr string, exitCode int, err error) {
	return e.sshExecWithin(ctx, e.opTimeout, remoteCmd)
}

func (e *RemoteExecutor) sshExecWithin(ctx context.Context, timeout time.Duration, remoteCmd string) (stdout, stderr string, exitCode int, err error) {
	if mkErr := ensureControlDir(filepath.Dir(e.controlPath)); mkErr != nil {
		return "", "", -1, mkErr
	}
	slots := slotsFor(e.controlPath)
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return "", "", -1, ctx.Err()
	}
	opCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// sshd hands the remote command to the user's login shell, which may
	// not be POSIX (fish), while remoteCmd is POSIX sh. So the only thing
	// that shell parses is "/bin/sh"; the real command goes to that sh as
	// a script on stdin (LOOM-90 review). The braces make sh read the
	// whole command before running any of it, and give it /dev/null as
	// stdin so nothing it runs can swallow the script.
	sshArgs := append(e.baseArgs(), "--", e.destination(), "/bin/sh")

	cmd := exec.CommandContext(opCtx, "ssh", sshArgs...)
	cmd.Stdin = strings.NewReader("{\n" + remoteCmd + "\n} </dev/null\n")
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	stdout, stderr = outBuf.String(), stripSSHBanner(errBuf.String())

	if runErr == nil {
		return stdout, stderr, 0, nil
	}
	if ctx.Err() == nil && errors.Is(opCtx.Err(), context.DeadlineExceeded) {
		return stdout, stderr, -1, &UnreachableError{Host: e.host, Failure: SSHTimeout, Detail: fmt.Sprintf("no answer within %s", timeout), Managed: e.sshConfig != ""}
	}
	if exitErr, ok := runErr.(*exec.ExitError); ok {
		if exitErr.ExitCode() == 255 {
			failure, detail := classifySSHFailure(stderr)
			if detail == "" {
				detail = runErr.Error()
			}
			return stdout, stderr, 255, &UnreachableError{Host: e.host, Failure: failure, Detail: detail, Managed: e.sshConfig != ""}
		}
		return stdout, stderr, exitErr.ExitCode(), nil
	}
	return "", "", -1, fmt.Errorf("targets: ssh: %w", runErr)
}

// run executes a tmux command remotely: args is shell-quoted per-argument
// and joined into the single command string ssh hands to the remote
// shell (ssh concatenates trailing arguments itself, so without quoting,
// shell metacharacters in e.g. send-keys content would be interpreted
// remotely).
func (e *RemoteExecutor) run(ctx context.Context, args ...string) (string, error) {
	remoteCmd := shellQuoteJoin(append([]string{"tmux", "-L", e.socket}, args...))
	stdout, stderr, exitCode, err := e.sshExec(ctx, remoteCmd)
	if err != nil {
		return "", err
	}
	if exitCode != 0 {
		return "", fmt.Errorf("targets: remote tmux %s: %s", args[0], firstNonEmpty(stderr, fmt.Sprintf("exit status %d", exitCode)))
	}
	return stdout, nil
}

// FileExists reports whether path exists on the target's filesystem, via
// `test -e` (exit 0 = exists, non-zero = doesn't — a normal negative
// result, not a Go-level error, same convention as HasSession).
func (e *RemoteExecutor) FileExists(ctx context.Context, path string) (bool, error) {
	remoteCmd := shellQuoteJoin([]string{"test", "-e", path})
	_, _, exitCode, err := e.sshExec(ctx, remoteCmd)
	if err != nil {
		return false, err
	}
	return exitCode == 0, nil
}

// RemoveFile best-effort removes path from the target's filesystem via
// `rm -f`, which itself doesn't error on a missing file.
func (e *RemoteExecutor) RemoveFile(ctx context.Context, path string) error {
	remoteCmd := shellQuoteJoin([]string{"rm", "-f", path})
	_, stderr, exitCode, err := e.sshExec(ctx, remoteCmd)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("targets: remove file: %s", firstNonEmpty(stderr, fmt.Sprintf("exit status %d", exitCode)))
	}
	return nil
}

func (e *RemoteExecutor) NewSession(ctx context.Context, session, dir, command string) error {
	return newSession(ctx, e.run, session, dir, command)
}

func (e *RemoteExecutor) NewSessionSize(ctx context.Context, session, dir, command string, cols, rows int) error {
	return newSessionSize(ctx, e.run, session, dir, command, cols, rows)
}

func (e *RemoteExecutor) PaneExited(ctx context.Context, target string) (*PaneExit, error) {
	return paneExited(ctx, e.run, target)
}

func (e *RemoteExecutor) HasSession(ctx context.Context, session string) (bool, error) {
	remoteCmd := shellQuoteJoin([]string{"tmux", "-L", e.socket, "has-session", "-t", session})
	_, stderr, exitCode, err := e.sshExec(ctx, remoteCmd)
	if err != nil {
		return false, err
	}
	if exitCode == 0 {
		return true, nil
	}
	// Only tmux's own "it isn't there" is a negative answer (LOOM-318).
	// Anything else, tmux missing (127), a permission error, a broken
	// socket, is an error: a caller must not take a session it couldn't
	// look at for one that's gone.
	if SessionAbsent(exitCode, stderr) {
		return false, nil
	}
	return false, fmt.Errorf("targets: remote tmux has-session: %s", firstNonEmpty(stderr, fmt.Sprintf("exit status %d", exitCode)))
}

// SendKey sends one key by its tmux name to target.
func (e *RemoteExecutor) SendKey(ctx context.Context, target, key string) error {
	if _, err := e.run(ctx, "send-keys", "-t", target, key); err != nil {
		return fmt.Errorf("targets: send key: %w", err)
	}
	return nil
}

func (e *RemoteExecutor) SendKeys(ctx context.Context, target, keys string, enter bool) error {
	if _, err := e.run(ctx, "send-keys", "-t", target, "-l", "--", keys); err != nil {
		return err
	}
	if enter {
		if _, err := e.run(ctx, "send-keys", "-t", target, "Enter"); err != nil {
			return err
		}
	}
	return nil
}

// PasteText loads and pastes the buffer in one ssh round trip: the text
// travels inside the script as printf's quoted argument (printf is a
// shell builtin, so no argument-length limit applies), since the
// script itself is ssh's stdin.
func (e *RemoteExecutor) PasteText(ctx context.Context, target, text string, enter bool) error {
	text, err := checkPaste(text)
	if err != nil {
		return err
	}
	buf := pasteBuffer(target)
	tmux := func(args ...string) string {
		return shellQuoteJoin(append([]string{"tmux", "-L", e.socket}, args...))
	}
	// -d deletes the buffer only on a paste that worked; a failed one
	// (an exited pane) mustn't leave the message readable on the tmux
	// server (show-buffer).
	script := shellQuoteJoin([]string{"printf", "%s", text}) + " | " +
		tmux("load-buffer", "-b", buf, "-") + " && " + tmux("paste-buffer", "-p", "-d", "-b", buf, "-t", target) +
		" || { " + tmux("delete-buffer", "-b", buf) + " 2>/dev/null; false; }"
	_, stderr, exitCode, err := e.sshExec(ctx, script)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("targets: remote tmux paste-buffer: %s", firstNonEmpty(stderr, fmt.Sprintf("exit status %d", exitCode)))
	}
	if enter {
		if _, err := e.run(ctx, "send-keys", "-t", target, "Enter"); err != nil {
			return err
		}
	}
	return nil
}

func (e *RemoteExecutor) CapturePane(ctx context.Context, target string) (string, error) {
	return e.run(ctx, captureArgs(target)...)
}

func (e *RemoteExecutor) KillSession(ctx context.Context, session string) error {
	_, err := e.run(ctx, "kill-session", "-t", session)
	return err
}

// DetachClients runs detachClientsScript in one SSH round trip. An
// unreachable target is ErrUnreachable, as for every other operation.
func (e *RemoteExecutor) DetachClients(ctx context.Context, session string) error {
	_, stderr, exitCode, err := e.sshExec(ctx, detachClientsScript(e.socket, session))
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("targets: remote detach clients of %s: %s", session, firstNonEmpty(strings.TrimSpace(stderr), fmt.Sprintf("exit status %d", exitCode)))
	}
	return nil
}

// RunOnce runs command once, non-interactively, over SSH (via sshExec —
// the same connection-multiplexed primitive run() and the file-existence
// methods share) and returns its combined stdout+stderr — e.g. many CLIs
// print --version to stderr, so both streams are captured rather than
// just stdout.
func (e *RemoteExecutor) RunOnce(ctx context.Context, command string) (string, error) {
	stdout, stderr, exitCode, err := e.sshExecWithin(ctx, e.runOnceTimeout, command)
	if err != nil {
		return "", err
	}
	output := stdout + stderr
	if exitCode != 0 {
		return output, fmt.Errorf("targets: run once: %s: exit status %d", command, exitCode)
	}
	return output, nil
}

// ControlMasterAlive reports whether an SSH ControlMaster is currently
// running for this executor's ControlPath — proof that multiplexing is
// actually in effect rather than each call paying a fresh handshake.
func (e *RemoteExecutor) ControlMasterAlive(ctx context.Context) (bool, error) {
	args := append(e.configArgs(),
		"-O", "check",
		"-o", e.controlPathOption(),
	)
	if e.port != 0 {
		args = append(args, "-p", strconv.Itoa(e.port))
	}
	args = append(args, e.extraArgs...)
	args = append(args, "--", e.destination())

	cmd := exec.CommandContext(ctx, "ssh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if _, ok := err.(*exec.ExitError); ok {
		return false, nil
	}
	return false, fmt.Errorf("targets: ssh -O check: %w", err)
}

func (e *RemoteExecutor) TmuxSocket() string { return e.socket }

// Close proactively tears down the SSH ControlMaster rather than relying
// solely on ControlPersist's idle timeout.
func (e *RemoteExecutor) Close() error {
	args := append(e.configArgs(),
		"-O", "exit",
		"-o", e.controlPathOption(),
	)
	if e.port != 0 {
		args = append(args, "-p", strconv.Itoa(e.port))
	}
	args = append(args, e.extraArgs...)
	args = append(args, "--", e.destination())

	cmd := exec.Command("ssh", args...)
	// "no such master" is the expected case when Close is called without
	// any prior operation having established one — not a real error.
	_ = cmd.Run()
	return nil
}

// shellQuoteJoin POSIX-single-quotes each argument and joins them with
// spaces, producing a single string safe to hand to a remote shell —
// required because ssh concatenates trailing arguments itself before the
// remote shell interprets them.
func shellQuoteJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}
