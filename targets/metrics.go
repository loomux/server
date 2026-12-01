package targets

import (
	"context"
	"time"

	"github.com/Loomux/server/internal/metrics"
)

// opName returns a stable operation name for metrics. It is intentionally
// a small fixed set rather than the full tmux command.
func opName(args ...string) string {
	if len(args) == 0 {
		return "unknown"
	}
	switch args[0] {
	case "new-session":
		return "new_session"
	case "has-session":
		return "has_session"
	case "send-keys":
		return "send_keys"
	case "capture-pane":
		return "capture_pane"
	case "kill-session":
		return "kill_session"
	default:
		return args[0]
	}
}

// metricsExecutor wraps a TargetExecutor and records Prometheus metrics
// for every operation (LOOM-103).
type metricsExecutor struct {
	inner   TargetExecutor
	metrics *metrics.Metrics
	kind    string
	name    string
}

func newMetricsExecutor(inner TargetExecutor, m *metrics.Metrics, kind, name string) TargetExecutor {
	if m == nil {
		return inner
	}
	e := &metricsExecutor{inner: inner, metrics: m, kind: kind, name: name}
	if p, ok := inner.(Poller); ok {
		return &metricsPollExecutor{metricsExecutor: e, poller: p}
	}
	return e
}

// metricsPollExecutor is metricsExecutor for an executor that is a
// Poller (LOOM-254): it stays one, so wrapping doesn't take batched
// polling away.
type metricsPollExecutor struct {
	*metricsExecutor
	poller Poller
}

func (e *metricsPollExecutor) Poll(ctx context.Context, req PollRequest) (*PollResult, error) {
	start := time.Now()
	res, err := e.poller.Poll(ctx, req)
	e.metrics.RecordTargetOp(e.kind, "poll", time.Since(start), opErrorReason(err), err)
	return res, err
}

func (e *metricsExecutor) TmuxSocket() string { return e.inner.TmuxSocket() }

func (e *metricsExecutor) NewSession(ctx context.Context, session, dir, command string) error {
	start := time.Now()
	err := e.inner.NewSession(ctx, session, dir, command)
	e.metrics.RecordTargetOp(e.kind, "new_session", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) NewSessionSize(ctx context.Context, session, dir, command string, cols, rows int) error {
	start := time.Now()
	err := e.inner.NewSessionSize(ctx, session, dir, command, cols, rows)
	e.metrics.RecordTargetOp(e.kind, "new_session", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) PaneExited(ctx context.Context, target string) (*PaneExit, error) {
	start := time.Now()
	exit, err := e.inner.PaneExited(ctx, target)
	e.metrics.RecordTargetOp(e.kind, "pane_exited", time.Since(start), opErrorReason(err), err)
	return exit, err
}

func (e *metricsExecutor) HasSession(ctx context.Context, session string) (bool, error) {
	start := time.Now()
	ok, err := e.inner.HasSession(ctx, session)
	e.metrics.RecordTargetOp(e.kind, "has_session", time.Since(start), opErrorReason(err), err)
	return ok, err
}

func (e *metricsExecutor) SendKeys(ctx context.Context, target, keys string, enter bool) error {
	start := time.Now()
	err := e.inner.SendKeys(ctx, target, keys, enter)
	e.metrics.RecordTargetOp(e.kind, "send_keys", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) PasteText(ctx context.Context, target, text string, enter bool) error {
	start := time.Now()
	err := e.inner.PasteText(ctx, target, text, enter)
	e.metrics.RecordTargetOp(e.kind, "paste_text", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) SendKey(ctx context.Context, target, key string) error {
	start := time.Now()
	err := e.inner.SendKey(ctx, target, key)
	e.metrics.RecordTargetOp(e.kind, "send_key", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) CapturePane(ctx context.Context, target string) (string, error) {
	start := time.Now()
	out, err := e.inner.CapturePane(ctx, target)
	e.metrics.RecordTargetOp(e.kind, "capture_pane", time.Since(start), opErrorReason(err), err)
	return out, err
}

func (e *metricsExecutor) KillSession(ctx context.Context, session string) error {
	start := time.Now()
	err := e.inner.KillSession(ctx, session)
	e.metrics.RecordTargetOp(e.kind, "kill_session", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) DetachClients(ctx context.Context, session string) error {
	start := time.Now()
	err := e.inner.DetachClients(ctx, session)
	e.metrics.RecordTargetOp(e.kind, "detach_clients", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) Close() error {
	return e.inner.Close()
}

func (e *metricsExecutor) FileExists(ctx context.Context, path string) (bool, error) {
	start := time.Now()
	ok, err := e.inner.FileExists(ctx, path)
	e.metrics.RecordTargetOp(e.kind, "file_exists", time.Since(start), opErrorReason(err), err)
	return ok, err
}

func (e *metricsExecutor) RemoveFile(ctx context.Context, path string) error {
	start := time.Now()
	err := e.inner.RemoveFile(ctx, path)
	e.metrics.RecordTargetOp(e.kind, "remove_file", time.Since(start), opErrorReason(err), err)
	return err
}

func (e *metricsExecutor) RunOnce(ctx context.Context, command string) (string, error) {
	start := time.Now()
	out, err := e.inner.RunOnce(ctx, command)
	e.metrics.RecordTargetOp(e.kind, "run_once", time.Since(start), opErrorReason(err), err)
	return out, err
}

// opErrorReason is the reason label for a failed operation: an
// unreachable target's SSH failure class (LOOM-85), as
// "unreachable_<class>", else the metrics package's generic reason.
func opErrorReason(err error) string {
	if u, ok := AsUnreachable(err); ok {
		return "unreachable_" + string(u.Failure)
	}
	return ""
}
