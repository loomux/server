package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/registry"
)

// The record of waits on the user (LOOM-322). Every function here that
// writes takes the transaction of the change it records, so a wait is
// never recorded without its change, nor missed.

// isTaskWait matches the waits a task is in, as opposed to an offer or a
// failed dispatch.
const isTaskWait = `kind IN ('prompt', 'awaiting')`

// openWait records that w opened.
func openWait(ctx context.Context, tx *sql.Tx, w registry.Wait, expiresAt *time.Time) error {
	if w.ConversationID == "" {
		return nil // no conversation to show it in
	}
	if w.WorkspaceID == "" {
		err := tx.QueryRowContext(ctx, `SELECT workspace_id FROM tasks WHERE conversation_id = ?
			ORDER BY updated_at DESC, rowid DESC LIMIT 1`, w.ConversationID).Scan(&w.WorkspaceID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqlite: open wait: %w", err)
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO waits
		(id, conversation_id, kind, workspace_id, task_id, dispatch_id, confirmation_id, opened_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(), w.ConversationID, string(w.Kind), w.WorkspaceID, w.TaskID, w.DispatchID, w.ConfirmationID,
		w.OpenedAt.UTC(), expiresAt)
	if err != nil {
		return fmt.Errorf("sqlite: open wait: %w", err)
	}
	return nil
}

// closeWaits closes the open waits matching where (with args) at at, or
// at the deadline of an offer already past it: that one expired, whatever
// came of it later. Never before one opened, should the clock have
// stepped back.
func closeWaits(ctx context.Context, tx *sql.Tx, reason registry.WaitCloseReason, at time.Time, where string, args ...any) error {
	at = at.UTC()
	_, err := tx.ExecContext(ctx, `UPDATE waits SET
			close_reason = CASE WHEN expires_at < ? THEN 'expired' ELSE ? END,
			closed_at = max(opened_at, min(COALESCE(expires_at, ?), ?))
		WHERE closed_at IS NULL AND `+where, append([]any{at, string(reason), at, at}, args...)...)
	if err != nil {
		return fmt.Errorf("sqlite: close waits: %w", err)
	}
	return nil
}

// taskWaitKind is the wait a task of this kind and status is in, or "".
// Only an agent waits on the user: a command or one-shot passes through
// awaiting-input on its way to completed.
func taskWaitKind(kind registry.TaskKind, status registry.TaskStatus) registry.WaitKind {
	if kind != registry.TaskKindAgent {
		return ""
	}
	switch status {
	case registry.TaskStatusNeedsAttention:
		return registry.WaitPrompt
	case registry.TaskStatusAwaitingInput:
		return registry.WaitAwaiting
	}
	return ""
}

// repliedTo reports whether the task of the open wait waitID got to this
// status, and class if it failed, because the user replied: it runs
// again, or the reply found the agent's session gone (reaped, crashed) or
// couldn't be sent to it. Nothing else fails a waiting task with those
// classes, except that a target can also be lost while the turn that
// opened the wait is relayed: that one takes a dispatch sent since.
func repliedTo(ctx context.Context, tx *sql.Tx, waitID string, status registry.TaskStatus, class registry.ErrorClass) (bool, error) {
	if status != registry.TaskStatusFailed {
		return status == registry.TaskStatusRunning, nil
	}
	switch class {
	case registry.ErrorClassSessionLost, registry.ErrorClassAgentExited, registry.ErrorClassSendFailed:
		return true, nil
	case registry.ErrorClassTargetUnreachable:
		var sent bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM waits w JOIN dispatches d ON d.conversation_id = w.conversation_id
			WHERE w.id = ? AND d.status IN ('queued', 'running') AND d.created_at > w.opened_at)`, waitID).Scan(&sent)
		if err != nil {
			return false, fmt.Errorf("sqlite: record task wait: %w", err)
		}
		return sent, nil
	}
	return false, nil
}

// recordTaskWait brings the open task wait of taskID's conversation in
// line with the task as just written: created, or its status written.
// That makes it the conversation's newest task, the only one a client
// looks at, so a wait of another task ends here. A prompt that replaced a
// prompt keeps the wait it is in.
func recordTaskWait(ctx context.Context, tx *sql.Tx, taskID string) error {
	var kind, status, errorClass string
	w := registry.Wait{TaskID: taskID}
	if err := tx.QueryRowContext(ctx, `SELECT kind, status, error_class, conversation_id, workspace_id, updated_at FROM tasks WHERE id = ?`, taskID).
		Scan(&kind, &status, &errorClass, &w.ConversationID, &w.WorkspaceID, &w.OpenedAt); err != nil {
		return fmt.Errorf("sqlite: record task wait: %w", err)
	}
	w.Kind = taskWaitKind(registry.TaskKind(kind), registry.TaskStatus(status))
	at := w.OpenedAt

	var openID, openTask, openKind string
	err := tx.QueryRowContext(ctx, `SELECT id, task_id, kind FROM waits
		WHERE closed_at IS NULL AND `+isTaskWait+` AND conversation_id = ?`, w.ConversationID).Scan(&openID, &openTask, &openKind)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("sqlite: record task wait: %w", err)
	case openTask == taskID && openKind == string(w.Kind):
		return nil
	default:
		if openTask == taskID && (status == string(registry.TaskStatusCompleted) || status == string(registry.TaskStatusFailed)) {
			// The turn that left the task awaiting input is still being
			// relayed, and its outcome is that the task is over: nothing
			// was ever asked of the user.
			res, err := tx.ExecContext(ctx, `DELETE FROM waits WHERE id = ? AND kind = 'awaiting' AND EXISTS (
				SELECT 1 FROM dispatches d WHERE d.conversation_id = waits.conversation_id
					AND d.status IN ('queued', 'running') AND d.created_at <= waits.opened_at)`, openID)
			if err != nil {
				return fmt.Errorf("sqlite: record task wait: %w", err)
			}
			if n, err := res.RowsAffected(); err != nil {
				return fmt.Errorf("sqlite: record task wait: %w", err)
			} else if n == 1 {
				return nil
			}
		}
		reason := registry.WaitEnded
		if openTask == taskID {
			replied, err := repliedTo(ctx, tx, openID, registry.TaskStatus(status), registry.ErrorClass(errorClass))
			if err != nil {
				return err
			}
			if replied {
				reason = registry.WaitAnswered
			}
		}
		if err := closeWaits(ctx, tx, reason, at, `id = ?`, openID); err != nil {
			return err
		}
	}
	if w.Kind == "" {
		return nil
	}
	return openWait(ctx, tx, w, nil)
}

// deleteTasks deletes the tasks matching where (with arg), ending their
// waits. A waiting task the deletion leaves as its conversation's newest
// is back in front of the user from now, not from when it first waited,
// so its updated_at moves to now too.
func deleteTasks(ctx context.Context, tx *sql.Tx, where, arg string) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT conversation_id FROM tasks WHERE `+where, arg)
	if err != nil {
		return 0, err
	}
	var conversations []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		conversations = append(conversations, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE `+where, arg)
	if err != nil {
		return 0, err
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	now := time.Now().UTC()
	for _, conversationID := range conversations {
		if conversationID == "" {
			continue // none, not one its tasks share; openWait records no wait for it
		}
		if err := closeWaits(ctx, tx, registry.WaitEnded, now, isTaskWait+` AND conversation_id = ?
			AND NOT EXISTS (SELECT 1 FROM tasks WHERE tasks.id = waits.task_id)`, conversationID); err != nil {
			return 0, err
		}
		var taskID, kind, status string
		var waiting bool
		err := tx.QueryRowContext(ctx, `SELECT id, kind, status, EXISTS (
				SELECT 1 FROM waits WHERE closed_at IS NULL AND `+isTaskWait+` AND task_id = tasks.id)
			FROM tasks WHERE conversation_id = ? ORDER BY updated_at DESC, rowid DESC LIMIT 1`, conversationID).
			Scan(&taskID, &kind, &status, &waiting)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if waiting || taskWaitKind(registry.TaskKind(kind), registry.TaskStatus(status)) == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, now, taskID); err != nil {
			return 0, err
		}
		if err := recordTaskWait(ctx, tx, taskID); err != nil {
			return 0, err
		}
	}
	return deleted, nil
}

// recordFailedDispatch opens a wait for d if it ended in a way that waits
// on the user: not one they cancelled, nor one a person took over.
func recordFailedDispatch(ctx context.Context, tx *sql.Tx, d *registry.Dispatch, updatedAt time.Time) error {
	if d.Status != registry.DispatchStatusFailed && d.Status != registry.DispatchStatusInterrupted {
		return nil
	}
	if d.ErrorClass == registry.ErrorClassCancelled || d.ErrorClass == registry.ErrorClassTakenOver {
		return nil
	}
	at := updatedAt
	if d.FinishedAt != nil {
		at = *d.FinishedAt
	}
	return openWait(ctx, tx, registry.Wait{ConversationID: d.ConversationID, Kind: registry.WaitFailed, DispatchID: d.ID, OpenedAt: at}, nil)
}

// waitEnd is when a stored wait ended and how: as its row says, or, for
// an offer nothing has settled yet, at its deadline once past it at now.
// nil while it is open.
func waitEnd(opened time.Time, expires, closed *time.Time, reason string, now time.Time) (*time.Time, registry.WaitCloseReason) {
	if closed != nil {
		return closed, registry.WaitCloseReason(reason)
	}
	if expires == nil || !now.After(*expires) {
		return nil, ""
	}
	if expires.Before(opened) {
		return &opened, registry.WaitExpired
	}
	return expires, registry.WaitExpired
}

func (s *Store) ListWaits(ctx context.Context, from, to time.Time) ([]*registry.Wait, time.Time, error) {
	now := time.Now()
	waits, err := s.queryWaits(ctx, now, `open_at_migration = 0 AND opened_at < ? AND COALESCE(closed_at, expires_at) > ?`,
		to.UTC(), from.UTC())
	if err != nil {
		return nil, time.Time{}, err
	}
	out := make([]*registry.Wait, 0, len(waits))
	for _, w := range waits {
		if w.ClosedAt != nil && w.ClosedAt.After(from) {
			out = append(out, w)
		}
	}
	unlisted, err := s.queryWaits(ctx, now, `open_at_migration = 1`)
	if err != nil {
		return nil, time.Time{}, err
	}
	// Read last: retention moves it forward before deleting, so whatever
	// either query above missed to it, this owns up to.
	var since time.Time
	if err := s.db.QueryRowContext(ctx, `SELECT since FROM wait_record`).Scan(&since); err != nil {
		return nil, time.Time{}, fmt.Errorf("sqlite: list waits: recorded since: %w", err)
	}
	for _, w := range unlisted {
		if w.ClosedAt != nil && w.ClosedAt.After(since) {
			since = *w.ClosedAt
		}
	}
	return out, since, nil
}

func (s *Store) ListOpenTaskWaits(ctx context.Context) ([]*registry.Wait, error) {
	return s.queryWaits(ctx, time.Now(), `closed_at IS NULL AND `+isTaskWait)
}

// queryWaits returns the waits matching where (with args) as they stand
// at now, oldest first.
func (s *Store) queryWaits(ctx context.Context, now time.Time, where string, args ...any) ([]*registry.Wait, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, conversation_id, kind, workspace_id, task_id, dispatch_id, confirmation_id,
		opened_at, expires_at, closed_at, close_reason FROM waits WHERE `+where+` ORDER BY opened_at, rowid`, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list waits: %w", err)
	}
	defer rows.Close()
	out := make([]*registry.Wait, 0)
	for rows.Next() {
		var w registry.Wait
		var kind, reason string
		var expires, closed *time.Time
		if err := rows.Scan(&w.ID, &w.ConversationID, &kind, &w.WorkspaceID, &w.TaskID, &w.DispatchID, &w.ConfirmationID,
			&w.OpenedAt, &expires, &closed, &reason); err != nil {
			return nil, fmt.Errorf("sqlite: list waits: %w", err)
		}
		w.Kind = registry.WaitKind(kind)
		w.ClosedAt, w.CloseReason = waitEnd(w.OpenedAt, expires, closed, reason, now)
		out = append(out, &w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list waits: %w", err)
	}
	return out, nil
}

func (s *Store) DeleteWaitsEndedBefore(ctx context.Context, cutoff time.Time) (int, error) {
	cutoff = cutoff.UTC()
	// First, so a delete cut short never leaves a gap unsaid.
	if _, err := s.db.ExecContext(ctx, `UPDATE wait_record SET since = ? WHERE since < ?`, cutoff, cutoff); err != nil {
		return 0, fmt.Errorf("sqlite: delete waits: %w", err)
	}
	// An offer nothing settled ended at its deadline; any other open wait
	// has none, and is kept.
	n, err := s.deleteInBatches(ctx, "waits", `COALESCE(closed_at, expires_at) < ?`, cutoff)
	if err != nil {
		return n, fmt.Errorf("sqlite: delete waits: %w", err)
	}
	return n, nil
}
