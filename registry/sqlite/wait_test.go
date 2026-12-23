package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Loomux/server/registry"
)

// beforeWaits is the last migration before the record of waits (LOOM-322).
const beforeWaits = 41

// waitsSeed is what was going on in a database when the record of waits
// began: every conversation is one case. conv-prompt and conv-reply wait
// on the user, conv-hidden's waiting task isn't its newest, conv-command
// and conv-one-shot have no agent, conv-failed's last turn failed,
// conv-retried's was retried, conv-cancelled's was cancelled, and
// conv-offer has a pending offer (o1) and an answered one.
const waitsSeed = `
INSERT INTO targets (id, name, kind, host, user, ssh_key_ref, created_at, updated_at)
VALUES ('tg', 'tg', 'local', '', '', '', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 08:00:00 +0000 UTC');
INSERT INTO workspaces (id, name, path, target_id, git_remote, tags, description, capabilities, status, is_dynamic, rolling_summary, created_at, updated_at)
VALUES ('ws', 'ws', '/srv/ws', 'tg', '', '[]', '', '[]', 'active', 0, '', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 08:00:00 +0000 UTC');
INSERT INTO tasks (id, workspace_id, kind, agent_type, tmux_session, status, conversation_id, created_at, updated_at) VALUES
('prompt', 'ws', 'agent', 'claude-code', 's1', 'needs-attention', 'conv-prompt', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC'),
('reply', 'ws', 'agent', 'claude-code', 's2', 'awaiting-input', 'conv-reply', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC'),
('hidden', 'ws', 'agent', 'claude-code', 's3', 'awaiting-input', 'conv-hidden', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC'),
('newer', 'ws', 'agent', 'claude-code', 's4', 'completed', 'conv-hidden', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00.5 +0000 UTC'),
('command', 'ws', 'command', '', 's5', 'awaiting-input', 'conv-command', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC'),
('oneshot', 'ws', 'one_shot', 'claude-code', '', 'awaiting-input', 'conv-one-shot', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC');
INSERT INTO dispatches (id, conversation_id, message, request_hash, status, error_class, created_at, updated_at, finished_at) VALUES
('d-failed', 'conv-failed', 'm', 'h', 'failed', 'internal', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC'),
('d-retried', 'conv-retried', 'm', 'h', 'failed', 'internal', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC'),
('d-retry', 'conv-retried', 'm', 'h', 'succeeded', '', '2026-12-01 10:00:00 +0000 UTC', '2026-12-01 11:00:00 +0000 UTC', '2026-12-01 11:00:00 +0000 UTC'),
('d-cancelled', 'conv-cancelled', 'm', 'h', 'failed', 'cancelled', '2026-12-01 08:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC', '2026-12-01 09:00:00 +0000 UTC');
INSERT INTO confirmations (id, conversation_id, kind, target_id, target_name, agent_type, command, workspace, git_remote, status, status_reason, created_at, expires_at, resolved_at) VALUES
('o1', 'conv-offer', 'run_command', 'tg', 'tg', '', 'ls', '', '', 'pending', '', '2026-12-01 08:00:00 +0000 UTC', '2999-12-01 08:15:00 +0000 UTC', NULL),
('o0', 'conv-offer', 'run_command', 'tg', 'tg', '', 'ls', '', '', 'approved', '', '2026-12-01 07:00:00 +0000 UTC', '2026-12-01 07:15:00 +0000 UTC', '2026-12-01 07:10:00 +0000 UTC');`

// openAtMigration opens waitsSeed with today's code, and returns when the
// record of waits began.
func openAtMigration(t *testing.T) (*Store, time.Time) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "waits.db")
	seedAt(t, dbPath, beforeWaits, waitsSeed)
	before := time.Now().UTC().Truncate(time.Millisecond)
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	began := recordedSince(t, s)
	if began.Before(before) || began.After(time.Now()) {
		t.Fatalf("recorded since %v, want the time of the migration, about %v", began, before)
	}
	return s, began
}

// recordedSince is what ListWaits says it is; nothing from before the
// migration may ever be listed.
func recordedSince(t *testing.T, s *Store) time.Time {
	t.Helper()
	waits, since, err := s.ListWaits(context.Background(), time.Time{}, time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ListWaits: %v", err)
	}
	if len(waits) != 0 {
		t.Errorf("listed waits from before the migration: %+v", waits[0])
	}
	return since
}

// openTaskWaits is each open task wait's opened_at, by task.
func openTaskWaits(t *testing.T, s *Store) map[string]time.Time {
	t.Helper()
	waits, err := s.ListOpenTaskWaits(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]time.Time{}
	for _, w := range waits {
		out[w.TaskID] = w.OpenedAt
	}
	return out
}

func writeStatus(t *testing.T, s *Store, id string, status registry.TaskStatus) *registry.Task {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	from := task.Status
	task.Status = status
	if applied, err := s.TransitionTask(context.Background(), task, from); err != nil || !applied {
		t.Fatalf("TransitionTask(%s, %s) = %v, %v", id, status, applied, err)
	}
	return task
}

// TestWaitsMigration (LOOM-322): what already waited when the record began
// is known to wait since then, is never listed, and moves the start of
// the complete record only once it ends. The subtests named with dashes
// are the migration cases of loomux/web's
// docs/design/today-historical-waits.vectors.json.
func TestWaitsMigration(t *testing.T) {
	ctx := context.Background()
	t.Run("an-untouched-wait-from-before-the-migration-moves-nothing", func(t *testing.T) {
		s, began := openAtMigration(t)
		got := openTaskWaits(t, s)
		if len(got) != 2 || !got["prompt"].Equal(began) || !got["reply"].Equal(began) {
			t.Errorf("open task waits = %v, want prompt and reply since %v", got, began)
		}
		var others string
		if err := s.db.QueryRow(`SELECT group_concat(kind || ' ' || dispatch_id || confirmation_id, ', ') FROM (
			SELECT * FROM waits WHERE kind IN ('failed', 'offer') ORDER BY kind)`).Scan(&others); err != nil {
			t.Fatal(err)
		}
		if others != "failed d-failed, offer o1" {
			t.Errorf("other waits = %q, want the latest failed turn and the pending offer", others)
		}
	})
	t.Run("a-replaced-prompt-from-before-the-migration-waits-since-it", func(t *testing.T) {
		s, began := openAtMigration(t)
		writeStatus(t, s, "prompt", registry.TaskStatusNeedsAttention)
		if got := openTaskWaits(t, s)["prompt"]; !got.Equal(began) {
			t.Errorf("waiting since %v, want still %v", got, began)
		}
		if got := recordedSince(t, s); !got.Equal(began) {
			t.Errorf("recorded since %v, want still %v", got, began)
		}
	})
	t.Run("replacing-a-prompt-from-before-the-migration-serves-nothing", func(t *testing.T) {
		s, _ := openAtMigration(t)
		writeStatus(t, s, "prompt", registry.TaskStatusNeedsAttention)
		answered := writeStatus(t, s, "prompt", registry.TaskStatusRunning)
		if got := recordedSince(t, s); !got.Equal(answered.UpdatedAt) {
			t.Errorf("recorded since %v, want when it was answered, %v", got, answered.UpdatedAt)
		}
	})
	t.Run("retrying-a-turn-that-failed-before-the-migration", func(t *testing.T) {
		s, _ := openAtMigration(t)
		d := &registry.Dispatch{ID: "d-again", ConversationID: "conv-failed", Message: "m", RequestHash: "h"}
		if err := s.CreateDispatch(ctx, d, nil); err != nil {
			t.Fatal(err)
		}
		if got := recordedSince(t, s); !got.Equal(d.CreatedAt) {
			t.Errorf("recorded since %v, want when it was retried, %v", got, d.CreatedAt)
		}
	})
	t.Run("offer-pending-at-the-migration-expired-after-midnight", func(t *testing.T) {
		s, _ := openAtMigration(t)
		if n, err := s.ExpirePendingConfirmations(ctx); err != nil || n != 1 {
			t.Fatalf("ExpirePendingConfirmations = %d, %v", n, err)
		}
		confs, err := s.ListConfirmationsByConversation(ctx, "conv-offer")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range confs {
			if c.ID == "o1" && !recordedSince(t, s).Equal(*c.ResolvedAt) {
				t.Errorf("recorded since %v, want when the offer was expired, %v", recordedSince(t, s), c.ResolvedAt)
			}
		}
	})
	t.Run("a wait that begins after it is listed", func(t *testing.T) {
		s, _ := openAtMigration(t)
		writeStatus(t, s, "reply", registry.TaskStatusRunning)
		opened := writeStatus(t, s, "reply", registry.TaskStatusAwaitingInput).UpdatedAt
		writeStatus(t, s, "reply", registry.TaskStatusRunning)
		waits, _, err := s.ListWaits(ctx, time.Time{}, time.Now())
		if err != nil || len(waits) != 1 || !waits[0].OpenedAt.Equal(opened) || waits[0].WorkspaceID != "ws" {
			t.Errorf("waits = %+v, %v, want the one since %v", waits, err, opened)
		}
	})
}
