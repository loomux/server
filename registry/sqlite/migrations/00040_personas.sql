-- LOOM-350: a target allow-lists, per agent type, the personas (Claude
-- Code agents, Codex profiles) a dispatch may launch it with, as JSON
-- keyed by agent type ({"claude-code":["reviewer"]}); existing targets
-- allow none. A dispatch keeps the persona it asked for, so a queued job
-- runs from its row alone, and a task records the one it was launched
-- with; existing rows asked for and ran with none.

-- +goose Up
ALTER TABLE targets ADD COLUMN personas TEXT NOT NULL DEFAULT '{}';
ALTER TABLE tasks ADD COLUMN persona TEXT NOT NULL DEFAULT '';
ALTER TABLE dispatches ADD COLUMN persona TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE dispatches DROP COLUMN persona;
ALTER TABLE tasks DROP COLUMN persona;
ALTER TABLE targets DROP COLUMN personas;
