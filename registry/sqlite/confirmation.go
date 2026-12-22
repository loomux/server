package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Loomux/server/registry"
)

const confirmationColumns = `id, conversation_id, dispatch_id, kind, target_id, target_name, agent_type, command,
	workspace, git_remote, status, status_reason, created_at, expires_at, resolved_at`

func (s *Store) CreateConfirmation(ctx context.Context, c *registry.Confirmation) error {
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	if c.Status == "" {
		c.Status = registry.ConfirmationPending
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: create confirmation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO confirmations (`+confirmationColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.ConversationID, nullIfEmpty(c.DispatchID), c.Kind, c.TargetID, c.TargetName, c.AgentType, c.Command,
		c.Workspace, c.GitRemote, string(c.Status), c.StatusReason, c.CreatedAt, c.ExpiresAt, c.ResolvedAt)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: confirmation %q exists", registry.ErrConflict, c.ID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create confirmation: %w", err)
	}
	if c.Status == registry.ConfirmationPending {
		expires := c.ExpiresAt.UTC()
		if err := openWait(ctx, tx, registry.Wait{ConversationID: c.ConversationID, Kind: registry.WaitOffer,
			ConfirmationID: c.ID, OpenedAt: c.CreatedAt}, &expires); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: create confirmation: %w", err)
	}
	return nil
}

func (s *Store) ResolveConfirmation(ctx context.Context, id string, status registry.ConfirmationStatus, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: resolve confirmation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UTC()
	res, err := tx.ExecContext(ctx, `UPDATE confirmations SET status = ?, status_reason = ?, resolved_at = ?
		WHERE id = ? AND status = 'pending'`, string(status), reason, now, id)
	if err != nil {
		return fmt.Errorf("sqlite: resolve confirmation: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		closed := registry.WaitAnswered
		if status == registry.ConfirmationExpired {
			closed = registry.WaitExpired
		}
		if err := closeWaits(ctx, tx, closed, now, `kind = 'offer' AND confirmation_id = ?`, id); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("sqlite: resolve confirmation: %w", err)
		}
		return nil
	}
	_ = tx.Rollback()
	var cur string
	err = s.db.QueryRowContext(ctx, `SELECT status FROM confirmations WHERE id = ?`, id).Scan(&cur)
	if err == sql.ErrNoRows {
		return fmt.Errorf("%w: confirmation %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("sqlite: resolve confirmation: %w", err)
	}
	return fmt.Errorf("%w: confirmation %q is %s", registry.ErrConflict, id, cur)
}

func (s *Store) ListConfirmationsByConversation(ctx context.Context, conversationID string) ([]*registry.Confirmation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+confirmationColumns+` FROM confirmations
		WHERE conversation_id = ? ORDER BY created_at, rowid`, conversationID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list confirmations: %w", err)
	}
	defer rows.Close()
	out := make([]*registry.Confirmation, 0)
	for rows.Next() {
		var c registry.Confirmation
		var dispatchID sql.NullString
		var status string
		if err := rows.Scan(&c.ID, &c.ConversationID, &dispatchID, &c.Kind, &c.TargetID, &c.TargetName, &c.AgentType,
			&c.Command, &c.Workspace, &c.GitRemote, &status, &c.StatusReason, &c.CreatedAt, &c.ExpiresAt, &c.ResolvedAt); err != nil {
			return nil, fmt.Errorf("sqlite: list confirmations: %w", err)
		}
		c.DispatchID = dispatchID.String
		c.Status = registry.ConfirmationStatus(status)
		out = append(out, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list confirmations: %w", err)
	}
	return out, nil
}

func (s *Store) ExpirePendingConfirmations(ctx context.Context) (int, error) {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sqlite: expire confirmations: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE confirmations SET status = 'expired', resolved_at = ?
		WHERE status = 'pending'`, now)
	if err != nil {
		return 0, fmt.Errorf("sqlite: expire confirmations: %w", err)
	}
	if err := closeWaits(ctx, tx, registry.WaitExpired, now, `kind = 'offer'`); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqlite: expire confirmations: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) DeleteConfirmationsResolvedBefore(ctx context.Context, cutoff time.Time) (int, error) {
	n, err := s.deleteInBatches(ctx, "confirmations",
		`status != 'pending' AND COALESCE(resolved_at, expires_at) < ?`, cutoff.UTC())
	if err != nil {
		return n, fmt.Errorf("sqlite: delete confirmations: %w", err)
	}
	return n, nil
}
