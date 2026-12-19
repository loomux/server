package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Loomux/server/registry"
)

// ErrNoPane: the task is a one-shot (registry.TaskKindOneShot, LOOM-351),
// which runs headless with no pane: there is nothing to attach to, type
// into or take over.
var ErrNoPane = errors.New("orchestrator: a one-shot task has no pane")

// StartOneShot records a one-shot task (LOOM-351) about to run in
// workspaceID: its row, running, with no tmux session, and the workspace
// active. The caller runs the agent itself (headless, stdin closed, never
// in a pane) and ends the task with FinishOneShot or Fail. It refuses an
// archived workspace, and an archive waits for it the way it waits for a
// launch (LOOM-318).
func (o *Orchestrator) StartOneShot(ctx context.Context, workspaceID, conversationID, agentType, taskID string,
	opts ...LaunchOption) (*registry.Task, error) {
	var lo launchOptions
	for _, opt := range opts {
		opt(&lo)
	}
	o.launches.begin(workspaceID)
	defer o.launches.end(workspaceID)
	now := time.Now().UTC()
	task := &registry.Task{
		ID:             taskID,
		WorkspaceID:    workspaceID,
		Kind:           registry.TaskKindOneShot,
		AgentType:      agentType,
		Status:         registry.TaskStatusRunning,
		ConversationID: conversationID,
		StartedAt:      &now,
		AgentArgs:      lo.agentArgs,
		Persona:        lo.persona,
	}
	// As LaunchWithID (LOOM-318): registered as a launch, so an archive
	// waits; the archived check, the row, then the workspace's status on
	// the row as it is now.
	err := o.store.UpdateWorkspaceIf(ctx, workspaceID, func(cur *registry.Workspace) error {
		if cur.Status == registry.WorkspaceStatusArchived {
			return &registry.ConflictError{Reason: "the workspace is archived"}
		}
		return errNoChange
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return nil, fmt.Errorf("orchestrator: start one-shot: %w", err)
	}
	if err := o.store.CreateTask(ctx, task); err != nil {
		return nil, fmt.Errorf("orchestrator: start one-shot: %w", err)
	}
	err = o.store.UpdateWorkspaceIf(ctx, workspaceID, func(cur *registry.Workspace) error {
		if cur.Status == registry.WorkspaceStatusArchived {
			return &registry.ConflictError{Reason: "the workspace was archived while the task started"}
		}
		if cur.Status != registry.WorkspaceStatusProvisioning {
			cur.Status = registry.WorkspaceStatusActive
		}
		cur.LastUsedAt = &now
		return nil
	})
	if err != nil {
		_ = o.failTask(context.WithoutCancel(ctx), task, task.Status,
			failureFor(registry.ErrorClassLaunchFailed, "start one-shot", err))
		return task, fmt.Errorf("orchestrator: start one-shot: %w", err)
	}
	o.recordTaskTransition("", string(task.Status), task.Kind)
	return task, nil
}

// FinishOneShot ends a one-shot task whose process exited with exitCode:
// completed with its stdout (output, already bounded and redacted) when
// it exited 0, failed (agent_exited, with stderrTail as the output tail)
// otherwise; the stdout is kept either way. from is the status the caller
// read before the run; the write is a compare-and-set against it
// (LOOM-262).
func (o *Orchestrator) FinishOneShot(ctx context.Context, taskID string, from registry.TaskStatus, exitCode int,
	output, stderrTail string) error {
	task, err := o.store.GetTask(ctx, taskID)
	if err != nil {
		return fmt.Errorf("orchestrator: finish one-shot: %w", err)
	}
	if task.Kind != registry.TaskKindOneShot {
		return fmt.Errorf("orchestrator: finish one-shot: task %q is a %s task, not a one-shot", taskID, task.Kind)
	}
	now := time.Now().UTC()
	task.CompletedAt = &now
	task.ExitCode = &exitCode
	task.Output = output
	task.Status = registry.TaskStatusCompleted
	if exitCode != 0 {
		task.Status = registry.TaskStatusFailed
		task.ErrorClass = registry.ErrorClassAgentExited
		task.FailureReason = fmt.Sprintf("the agent exited with status %d", exitCode)
		task.OutputTail = stderrTail
	}
	if err := o.transition(ctx, "finish one-shot", task, from); err != nil {
		return fmt.Errorf("orchestrator: finish one-shot: %w", err)
	}
	return o.idleIfActive(ctx, task.WorkspaceID)
}
