-- LOOM-351: a one-shot task (kind 'one_shot') runs an agent headless for
-- one prompt and keeps what it printed on stdout (output). A dispatch can
-- ask for one; it keeps that with the request (one_shot), so a queued job
-- runs from its row alone. Existing rows asked for none and kept no
-- output.
--
-- SQLite can't ALTER a CHECK constraint, so tasks is rebuilt, as in 00008
-- and 00013 (see 00008 for why NO TRANSACTION and one statement block).
-- task_turns and task_holds name tasks by name, so they hold through the
-- rename; foreign keys are off so dropping the old table cascades nothing.

-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin
PRAGMA foreign_keys = OFF;
BEGIN;

CREATE TABLE tasks_new (
    id              TEXT PRIMARY KEY,
    workspace_id    TEXT NOT NULL REFERENCES workspaces (id) ON DELETE RESTRICT,
    kind            TEXT NOT NULL CHECK (kind IN ('agent', 'shell', 'command', 'one_shot')),
    agent_type      TEXT NOT NULL DEFAULT '',
    tmux_session    TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('running', 'awaiting-input', 'human-takeover', 'needs-attention', 'completed', 'failed')),
    conversation_id TEXT NOT NULL,
    created_at      TIMESTAMP NOT NULL,
    updated_at      TIMESTAMP NOT NULL,
    started_at      TIMESTAMP,
    completed_at    TIMESTAMP,
    reaped_at       TIMESTAMP,
    command         TEXT NOT NULL DEFAULT '',
    exit_code       INTEGER,
    failure_reason  TEXT NOT NULL DEFAULT '',
    error_class     TEXT NOT NULL DEFAULT '',
    output_tail     TEXT NOT NULL DEFAULT '',
    attention       TEXT NOT NULL DEFAULT '',
    agent_model     TEXT NOT NULL DEFAULT '',
    agent_effort    TEXT NOT NULL DEFAULT '',
    persona         TEXT NOT NULL DEFAULT '',
    output          TEXT NOT NULL DEFAULT ''
);
INSERT INTO tasks_new (id, workspace_id, kind, agent_type, tmux_session, status, conversation_id,
                       created_at, updated_at, started_at, completed_at, reaped_at, command, exit_code,
                       failure_reason, error_class, output_tail, attention, agent_model, agent_effort, persona)
    SELECT id, workspace_id, kind, agent_type, tmux_session, status, conversation_id,
           created_at, updated_at, started_at, completed_at, reaped_at, command, exit_code,
           failure_reason, error_class, output_tail, attention, agent_model, agent_effort, persona
    FROM tasks;
DROP TABLE tasks;
ALTER TABLE tasks_new RENAME TO tasks;
CREATE INDEX idx_tasks_workspace_id ON tasks (workspace_id);
CREATE INDEX idx_tasks_conversation_id ON tasks (conversation_id);

ALTER TABLE dispatches ADD COLUMN one_shot INTEGER NOT NULL DEFAULT 0;

COMMIT;
PRAGMA foreign_keys = ON;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
PRAGMA foreign_keys = OFF;
BEGIN;

-- A one-shot dispatch not yet finished would run as a pane's after the
-- downgrade, from a row that no longer says otherwise: it ends
-- interrupted instead (review of #608).
UPDATE dispatches SET status = 'interrupted', error_class = 'interrupted',
    error = 'loomuxd was downgraded to a version without one-shot dispatches before this one finished',
    finished_at = CURRENT_TIMESTAMP
    WHERE one_shot = 1 AND status IN ('queued', 'running');
ALTER TABLE dispatches DROP COLUMN one_shot;

-- One-shot tasks have no earlier form: they go, as their deletion would
-- take them (turns and holds with them, messages kept unlinked).
UPDATE messages SET task_id = NULL WHERE task_id IN (SELECT id FROM tasks WHERE kind = 'one_shot');
DELETE FROM task_turns WHERE task_id IN (SELECT id FROM tasks WHERE kind = 'one_shot');
DELETE FROM task_holds WHERE task_id IN (SELECT id FROM tasks WHERE kind = 'one_shot');
CREATE TABLE tasks_old (
    id              TEXT PRIMARY KEY,
    workspace_id    TEXT NOT NULL REFERENCES workspaces (id) ON DELETE RESTRICT,
    kind            TEXT NOT NULL CHECK (kind IN ('agent', 'shell', 'command')),
    agent_type      TEXT NOT NULL DEFAULT '',
    tmux_session    TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('running', 'awaiting-input', 'human-takeover', 'needs-attention', 'completed', 'failed')),
    conversation_id TEXT NOT NULL,
    created_at      TIMESTAMP NOT NULL,
    updated_at      TIMESTAMP NOT NULL,
    started_at      TIMESTAMP,
    completed_at    TIMESTAMP,
    reaped_at       TIMESTAMP,
    command         TEXT NOT NULL DEFAULT '',
    exit_code       INTEGER,
    failure_reason  TEXT NOT NULL DEFAULT '',
    error_class     TEXT NOT NULL DEFAULT '',
    output_tail     TEXT NOT NULL DEFAULT '',
    attention       TEXT NOT NULL DEFAULT '',
    agent_model     TEXT NOT NULL DEFAULT '',
    agent_effort    TEXT NOT NULL DEFAULT '',
    persona         TEXT NOT NULL DEFAULT ''
);
INSERT INTO tasks_old
    SELECT id, workspace_id, kind, agent_type, tmux_session, status, conversation_id,
           created_at, updated_at, started_at, completed_at, reaped_at, command, exit_code,
           failure_reason, error_class, output_tail, attention, agent_model, agent_effort, persona
    FROM tasks WHERE kind <> 'one_shot';
DROP TABLE tasks;
ALTER TABLE tasks_old RENAME TO tasks;
CREATE INDEX idx_tasks_workspace_id ON tasks (workspace_id);
CREATE INDEX idx_tasks_conversation_id ON tasks (conversation_id);

COMMIT;
PRAGMA foreign_keys = ON;
-- +goose StatementEnd
