-- LOOM-322: when each wait on the user opened and closed, so a past day
-- can show it. Rows are written with the task, offer and dispatch changes
-- they record (registry/sqlite/wait.go).
--
-- wait_record.since is the time from which no ended wait is missing: now,
-- and later the retention horizon. What was already waiting gets a row
-- too, marked open_at_migration, with now as its opened_at, its real start
-- not being known: it is never listed, and once it closes, the record is
-- complete only from its closed_at on.
--
-- expires_at is an offer's deadline: past it, a row still open reads as
-- expired then. Times are written as the driver writes a UTC time, so
-- they compare as text.

-- +goose Up
CREATE TABLE waits (
    id                TEXT PRIMARY KEY,
    conversation_id   TEXT NOT NULL,
    kind              TEXT NOT NULL CHECK (kind IN ('offer', 'prompt', 'awaiting', 'failed')),
    workspace_id      TEXT NOT NULL DEFAULT '',
    task_id           TEXT NOT NULL DEFAULT '',
    dispatch_id       TEXT NOT NULL DEFAULT '',
    confirmation_id   TEXT NOT NULL DEFAULT '',
    opened_at         TIMESTAMP NOT NULL,
    expires_at        TIMESTAMP,
    closed_at         TIMESTAMP,
    close_reason      TEXT NOT NULL DEFAULT '' CHECK (close_reason IN ('', 'answered', 'expired', 'ended')),
    open_at_migration BOOLEAN NOT NULL DEFAULT 0
);
-- At most one task of a conversation waits.
CREATE UNIQUE INDEX waits_open_task ON waits(conversation_id) WHERE closed_at IS NULL AND kind IN ('prompt', 'awaiting');
CREATE INDEX waits_open ON waits(conversation_id) WHERE closed_at IS NULL;
CREATE INDEX waits_closed_at ON waits(closed_at);

CREATE TABLE wait_record (
    id    INTEGER PRIMARY KEY CHECK (id = 1),
    since TIMESTAMP NOT NULL
);
INSERT INTO wait_record (id, since) VALUES (1, strftime('%Y-%m-%d %H:%M:%f', 'now') || ' +0000 UTC');

INSERT INTO waits (id, conversation_id, kind, workspace_id, task_id, opened_at, open_at_migration)
SELECT lower(hex(randomblob(16))), conversation_id,
       CASE status WHEN 'needs-attention' THEN 'prompt' ELSE 'awaiting' END,
       workspace_id, id, (SELECT since FROM wait_record), 1
FROM (
    SELECT *, ROW_NUMBER() OVER (PARTITION BY conversation_id ORDER BY updated_at DESC, rowid DESC) AS n
    FROM tasks WHERE conversation_id != ''
)
WHERE n = 1 AND kind = 'agent' AND status IN ('needs-attention', 'awaiting-input');

INSERT INTO waits (id, conversation_id, kind, dispatch_id, opened_at, open_at_migration)
SELECT lower(hex(randomblob(16))), conversation_id, 'failed', id, (SELECT since FROM wait_record), 1
FROM (
    SELECT *, ROW_NUMBER() OVER (PARTITION BY conversation_id ORDER BY rowid DESC) AS n
    FROM dispatches
)
WHERE n = 1 AND status IN ('failed', 'interrupted') AND error_class NOT IN ('cancelled', 'taken_over');

INSERT INTO waits (id, conversation_id, kind, confirmation_id, opened_at, expires_at, open_at_migration)
SELECT lower(hex(randomblob(16))), conversation_id, 'offer', id, (SELECT since FROM wait_record), expires_at, 1
FROM confirmations WHERE status = 'pending';

-- +goose Down
DROP TABLE wait_record;
DROP TABLE waits;
