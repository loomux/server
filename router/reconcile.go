package router

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

// bootRetry and bootRetryFor pace startup reconciliation's retries of a
// target it can't reach yet: right after a restart the network sidecar
// may not be up, which says nothing about the target (LOOM-82).
var (
	bootRetry    = 5 * time.Second
	bootRetryFor = 2 * time.Minute
)

// restartLostReason is why a task whose session vanished while loomuxd
// was down is failed (LOOM-82).
const restartLostReason = "its session was gone after loomuxd restarted"

// errSessionUnknown marks a turn that failed because its session couldn't
// be checked (not "gone"): its task is left as it is (LOOM-318).
var errSessionUnknown = errors.New("its session couldn't be checked; the task is left as it is")

// ResumeDispatch is how a dispatch job a previous loomuxd left running
// carries on (LOOM-82): when its conversation has an agent task still
// running, the returned func waits on that agent's turn — waiting is
// stateless, a marker or an idle pane either way — relays it and records
// the reply, as the interrupted dispatch would have. nil when there is
// no such task (the job was still routing or provisioning) and nothing
// to resume. taskID is the task it waits on, for ReconcileTasks to
// leave alone.
func (r *Router) ResumeDispatch(ctx context.Context, d *registry.Dispatch) (taskID string,
	run func(context.Context, *registry.Dispatch) (string, error)) {
	// A one-shot's own run is never resumed (its output isn't collected
	// after a restart), and a pane turn running in the same conversation
	// isn't its: waiting on that one would record the pane's reply as the
	// one-shot's (review of #608).
	if d.OneShot {
		return "", nil
	}
	task, err := r.runningAgentTask(ctx, d.ConversationID)
	if err != nil {
		r.logger.Error("dispatch not resumed", "dispatch_id", d.ID, "error", err)
		return "", nil
	}
	if task == nil {
		return "", nil
	}
	return task.ID, func(ctx context.Context, d *registry.Dispatch) (reply string, err error) {
		unlock, err := r.conversations.lock(ctx, d.ConversationID)
		if err != nil {
			return "", fmt.Errorf("router: resume: waiting for the conversation's previous turn: %w", err)
		}
		defer unlock()
		ctx = withTurnLog(ctx, turnLog{dispatchID: d.ID, userMessageLogged: true})
		log := r.logger.With("conversation_id", d.ConversationID, "dispatch_id", d.ID, "workspace_id", task.WorkspaceID,
			"task_id", task.ID, "agent_type", task.AgentType)
		failClass := registry.ErrorClassInternal
		defer func() { r.failTurnOnError(ctx, log, task.ID, failClass, err) }()

		live, err := r.sessionIsLiveAtBoot(ctx, task)
		if err != nil {
			// Unknown is not gone (LOOM-318): the turn fails, the task is
			// left as it is (failTurnOnError skips errSessionUnknown), so a
			// session that may still run isn't hidden as failed.
			return "", fmt.Errorf("router: resume: %w: %w", errSessionUnknown, err)
		}
		if !live {
			if err := r.orch.Fail(ctx, task.ID, task.Status, registry.TaskFailure{
				Class: registry.ErrorClassSessionLost, Reason: restartLostReason,
			}); err != nil {
				return "", fmt.Errorf("router: resume: %w", err)
			}
			return "", fmt.Errorf("router: resume: the %s agent's session was gone after loomuxd restarted, so its reply is lost; "+
				"send your message again", task.AgentType)
		}
		log.Info("agent dispatch resumed after restart")
		return r.awaitTurn(ctx, log, task, d.Message, time.Now(), &failClass)
	}
}

// runningAgentTask is conversationID's agent task that is mid-turn, if any.
func (r *Router) runningAgentTask(ctx context.Context, conversationID string) (*registry.Task, error) {
	tasks, err := r.store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	var found *registry.Task
	for _, t := range tasks {
		if t.ConversationID == conversationID && t.Kind == registry.TaskKindAgent && t.Status == registry.TaskStatusRunning &&
			(found == nil || t.UpdatedAt.After(found.UpdatedAt)) {
			found = t
		}
	}
	return found, nil
}

// TasksLeftRunning lists the tasks a previous loomuxd left mid-turn
// (LOOM-82), for ReconcileTasks.
//
// Call it at startup before anything can launch a task (LOOM-303): a
// launch writes its task's row, running, before it starts the session,
// so a list read later can hold a task of this process's own with no
// session yet, which ReconcileTasks would fail as lost in the restart.
func (r *Router) TasksLeftRunning(ctx context.Context) ([]*registry.Task, error) {
	tasks, err := r.store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	var left []*registry.Task
	for _, t := range tasks {
		if t.Status == registry.TaskStatusRunning {
			left = append(left, t)
		}
	}
	return left, nil
}

// ReconcileTasks settles the tasks in left, as TasksLeftRunning listed
// them at startup, that no resumed dispatch is waiting on (LOOM-82):
// one whose session is gone is failed — nothing will ever finish it —
// and a command whose process exited meanwhile is finished with its
// exit code. A live agent with nobody waiting is left to the next
// message. skip holds the tasks resumed dispatches have taken. Errors
// are logged per task: one unreachable target mustn't stop the rest.
func (r *Router) ReconcileTasks(ctx context.Context, left []*registry.Task, skip map[string]bool) {
	var pending []*registry.Task
	for _, t := range left {
		if !skip[t.ID] {
			pending = append(pending, t)
		}
	}
	// A target that can't be reached yet is retried until bootRetryFor.
	deadline := time.Now().Add(bootRetryFor)
	for len(pending) > 0 {
		var retry []*registry.Task
		for _, t := range pending {
			switch err := r.reconcileTask(ctx, t); {
			case errors.Is(err, targets.ErrUnreachable):
				retry = append(retry, t)
			case err != nil:
				// tmux couldn't answer (LOOM-318): not "gone", so the task is
				// left as it is; the next message to it, or the sweep, looks again.
				r.logger.Warn("task not reconciled: its session couldn't be checked", "task_id", t.ID,
					"workspace_id", t.WorkspaceID, "error", err)
			}
		}
		if len(retry) == 0 || time.Now().After(deadline) {
			for _, t := range retry {
				r.logger.Warn("task not reconciled: its target stayed unreachable", "task_id", t.ID)
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(bootRetry):
		}
		pending = retry
	}
}

// reconcileTask settles one task for ReconcileTasks. It returns an
// error when the target couldn't be reached, or tmux couldn't be asked.
func (r *Router) reconcileTask(ctx context.Context, t *registry.Task) error {
	log := r.logger.With("task_id", t.ID, "workspace_id", t.WorkspaceID, "task_kind", string(t.Kind))
	if t.Kind == registry.TaskKindOneShot {
		// Its run belonged to a dispatch of the previous process (LOOM-351);
		// nothing collects its output now. It is failed, then its process
		// is stopped and its files removed, best effort: on a target
		// without timeout(1), loomuxd is all that bounds it (review of
		// #608).
		if err := r.orch.Fail(ctx, t.ID, t.Status, registry.TaskFailure{Class: registry.ErrorClassSessionLost,
			Reason: "loomuxd restarted while the one-shot ran; its output was not collected"}); err != nil {
			log.Error("task not reconciled", "error", err)
			return nil
		}
		log.Info("failed a one-shot task a restart cut off")
		if exec, err := r.executorFor(ctx, t); err != nil {
			log.Warn("one-shot not stopped after the restart", "error", err)
		} else if jobDir, err := r.oneShotJobDir(ctx, exec, t.ID); err != nil {
			log.Warn("one-shot not stopped after the restart", "error", err)
		} else {
			r.abandonOneShot(ctx, log, exec, jobDir)
		}
		return nil
	}
	exec, err := r.executorFor(ctx, t)
	if err != nil {
		log.Warn("task not reconciled", "error", err)
		return nil
	}
	live, err := exec.HasSession(ctx, t.TmuxSession)
	if err != nil {
		return err
	}
	if !live {
		if err := r.orch.Fail(ctx, t.ID, t.Status, registry.TaskFailure{Class: registry.ErrorClassSessionLost, Reason: restartLostReason}); err != nil {
			log.Error("task not reconciled", "error", err)
			return nil
		}
		log.Info("failed a task whose session was gone after the restart")
		return nil
	}
	if t.Kind != registry.TaskKindCommand {
		log.Info("left a live agent task for the next message")
		return nil
	}
	exit, err := exec.PaneExited(ctx, t.TmuxSession)
	if err != nil || exit == nil {
		return nil
	}
	if err := r.orch.FinishCommand(ctx, t.ID, t.Status, exit.Status); err != nil {
		log.Error("task not reconciled", "error", err)
		return nil
	}
	log.Info("finished a command that exited while loomuxd was down", "exit_code", exit.Status)
	return nil
}

// sessionIsLiveAtBoot is sessionIsLive, retrying a target that can't be
// reached yet (see bootRetry).
func (r *Router) sessionIsLiveAtBoot(ctx context.Context, task *registry.Task) (bool, error) {
	deadline := time.Now().Add(bootRetryFor)
	for {
		live, err := r.sessionIsLive(ctx, task)
		if !errors.Is(err, targets.ErrUnreachable) || time.Now().After(deadline) {
			return live, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(bootRetry):
		}
	}
}
