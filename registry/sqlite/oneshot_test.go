package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/Loomux/server/registry"
)

// LOOM-351: migration 41 rebuilds tasks to take kind 'one_shot' and keeps
// every row, its turns, holds and messages, with foreign keys enforced;
// down removes one-shot tasks (their messages kept, unlinked) and keeps
// the rest.
func TestMigration41OneShot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "migrate.db")
	db, err := sql.Open("sqlite", dsn(dbPath))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	goose.SetTableName("schema_migrations")
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatalf("SetDialect: %v", err)
	}
	if err := goose.UpTo(db, "migrations", 40); err != nil {
		t.Fatalf("goose.UpTo(40): %v", err)
	}
	for _, stmt := range []string{
		`INSERT INTO targets (id, name, kind, created_at, updated_at) VALUES ('t1', 'local', 'local', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO workspaces (id, name, path, target_id, status, created_at, updated_at)
		 VALUES ('w1', 'ws', '/tmp', 't1', 'active', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		`INSERT INTO tasks (id, workspace_id, kind, agent_type, tmux_session, status, conversation_id, created_at, updated_at,
		                    attention, agent_model, agent_effort, persona)
		 VALUES ('k1', 'w1', 'agent', 'claude-code', 'loomux-x', 'running', 'c1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP,
		         '', 'opus', 'high', 'reviewer')`,
		`INSERT INTO messages (id, conversation_id, task_id, role, content, created_at)
		 VALUES ('m1', 'c1', 'k1', 'user', 'hi', CURRENT_TIMESTAMP)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open (applies 00041): %v", err)
	}
	defer store.Close()
	task, err := store.GetTask(ctx, "k1")
	if err != nil || task.Persona != "reviewer" || task.AgentArgs.Model != "opus" || task.AgentArgs.Effort != "high" ||
		task.TmuxSession != "loomux-x" || task.Output != "" {
		t.Fatalf("task after migration = %+v, %v", task, err)
	}
	for _, stmt := range []string{
		`INSERT INTO tasks (id, workspace_id, kind, agent_type, tmux_session, status, conversation_id, created_at, updated_at, output)
		 VALUES ('k2', 'w1', 'one_shot', 'codex', '', 'completed', 'c1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'LGTM')`,
		`INSERT INTO messages (id, conversation_id, task_id, role, content, created_at)
		 VALUES ('m2', 'c1', 'k2', 'assistant', 'LGTM', CURRENT_TIMESTAMP)`,
	} {
		if _, err := store.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("after migration %q: %v", stmt, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tasks (id, workspace_id, kind, tmux_session, status, conversation_id, created_at, updated_at)
		VALUES ('k3', 'no-such-workspace', 'agent', 's', 'running', 'c1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`); err == nil {
		t.Error("foreign keys not enforced after migration")
	}
	var violations int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil || violations != 0 {
		t.Errorf("foreign_key_check after migration: %d, %v", violations, err)
	}
	for _, index := range []string{"idx_tasks_workspace_id", "idx_tasks_conversation_id"} {
		var n int
		if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index).
			Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s after migration: %d, %v", index, n, err)
		}
	}

	// Dispatches: a one-shot still queued, a one-shot done, a pane's
	// queued.
	for _, d := range []*registry.Dispatch{
		{ID: "d1", ConversationID: "c1", Message: "review", RequestHash: "h1", Status: registry.DispatchStatusQueued, OneShot: true},
		{ID: "d2", ConversationID: "c1", Message: "review", RequestHash: "h2", Status: registry.DispatchStatusSucceeded, OneShot: true},
		{ID: "d3", ConversationID: "c2", Message: "build", RequestHash: "h3", Status: registry.DispatchStatusQueued},
	} {
		if err := store.CreateDispatch(ctx, d, nil); err != nil {
			t.Fatalf("CreateDispatch(%s): %v", d.ID, err)
		}
	}

	migrateMu.Lock()
	err = goose.DownTo(store.db, "migrations", 40)
	migrateMu.Unlock()
	if err != nil {
		t.Fatalf("goose.DownTo(40): %v", err)
	}
	var tasks, messages int
	var unlinked sql.NullString
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM tasks), (SELECT count(*) FROM messages),
		(SELECT task_id FROM messages WHERE id = 'm2')`).Scan(&tasks, &messages, &unlinked); err != nil ||
		tasks != 1 || messages != 2 || unlinked.Valid {
		t.Errorf("after down: %d tasks, %d messages, m2 task %v, %v; want 1, 2, unlinked", tasks, messages, unlinked, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE tasks SET kind = 'one_shot' WHERE id = 'k1'`); err == nil {
		t.Error("after down: kind 'one_shot' still accepted")
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_foreign_key_check`).Scan(&violations); err != nil || violations != 0 {
		t.Errorf("foreign_key_check after down: %d, %v", violations, err)
	}
	// A one-shot not yet run would run as a pane's: it ends interrupted
	// (review of #608). The others are left as they were.
	for id, want := range map[string]string{"d1": "interrupted", "d2": "succeeded", "d3": "queued"} {
		var status, class string
		if err := store.db.QueryRowContext(ctx, `SELECT status, error_class FROM dispatches WHERE id = ?`, id).Scan(&status, &class); err != nil ||
			status != want || (want == "interrupted") != (class == "interrupted") {
			t.Errorf("after down: dispatch %s = %s (%s), %v; want %s", id, status, class, err, want)
		}
	}
}
