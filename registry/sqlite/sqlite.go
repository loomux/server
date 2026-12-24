// Package sqlite is a registry.Store implementation backed by SQLite via
// the pure-Go modernc.org/sqlite driver (no cgo), so the server can still
// build as a single static binary.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	"github.com/Loomux/server/registry"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store is a registry.Store backed by a SQLite database.
type Store struct {
	db        *sql.DB
	masterKey []byte // nil unless WithMasterKey was passed to Open
	logger    *slog.Logger
	// retentionBatch is how many rows a retention delete removes per
	// transaction (deleteInBatches); a test lowers it, and sees each
	// chunk's count through afterRetentionChunk when that is set.
	retentionBatch      int
	afterRetentionChunk func(table string, deleted int)
	// afterTasksRead, when set (by a test), runs right after
	// UpdateWorkspaceIfWithTasks reads the tasks, inside its transaction.
	afterTasksRead func()
}

// Open opens (creating if necessary) a SQLite database at path and applies
// any pending migrations. The design spec calls for migrations tracked in
// a "schema_migrations" table; goose's own default table name doesn't
// match, so it's overridden here to keep that contract regardless of
// which migration tool runs it.
//
// Credential operations (§7's vault) need an AES-256 key, supplied via
// WithMasterKey — most callers never touch credentials, so this is an
// option, not a required parameter; a credential operation attempted
// without one fails fast with a clear error instead.

// sqliteBusyTimeout is the per-connection busy timeout applied to every
// pooled SQLite connection. 5s is long enough to absorb the short races
// between the background reaper and foreground Dispatch paths (LOOM-34)
// while staying short enough to fail fast if a real deadlock occurs.
const sqliteBusyTimeout = 5000

// dsn builds a driver DSN that applies foreign-key enforcement and a busy
// timeout on every connection the pool opens. Using DSN parameters instead
// of db.Exec("PRAGMA ...") is required because PRAGMAs set via Exec only
// affect the single connection the statement happens to run on (LOOM-67).
//
// It also puts the database in WAL mode and begins every transaction
// IMMEDIATE (LOOM-248). In the rollback journal a reader blocks every
// commit, so concurrent provisioning runs' reads held off one another's
// writes past the busy timeout (SQLITE_BUSY); in WAL, readers and the one
// writer don't wait on each other. A deferred transaction that reads and
// then writes can't wait for the write lock (SQLite fails it with
// SQLITE_BUSY at once rather than deadlock, the busy timeout unused);
// IMMEDIATE takes the lock at BEGIN, where the busy timeout applies.
// WAL is a property of the file, kept once set: the first Open converts
// it, and it adds the -wal and -shm files beside it.
func dsn(path string) string {
	if path == "" {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return fmt.Sprintf("%s%s_foreign_keys=1&_busy_timeout=%d&_journal_mode=WAL&_txlock=immediate", path, sep, sqliteBusyTimeout)
}

func Open(path string, opts ...Option) (*Store, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", path, err)
	}

	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}

	s := &Store{db: db, retentionBatch: defaultRetentionBatch, logger: slog.Default()}
	for _, opt := range opts {
		opt(s)
	}
	if s.masterKey != nil {
		if err := s.resealCredentials(context.Background()); err != nil {
			db.Close()
			return nil, err
		}
		if err := s.resealRouterTiers(context.Background()); err != nil {
			db.Close()
			return nil, err
		}
	}
	return s, nil
}

// migrateMu serialises migrate: goose keeps its table name, file system,
// logger and dialect in package variables, so two stores opened at once
// (parallel tests, each with a database of its own) would race on them.
var migrateMu sync.Mutex

// migrate applies every pending migration to db.
func migrate(db *sql.DB) error {
	migrateMu.Lock()
	defer migrateMu.Unlock()
	goose.SetTableName("schema_migrations")
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		return fmt.Errorf("sqlite: set migration dialect: %w", err)
	}
	if err := recordMigration41(db); err != nil {
		return err
	}
	if err := goose.Up(db, "migrations"); err != nil {
		return fmt.Errorf("sqlite: run migrations: %w", err)
	}
	return nil
}

// recordMigration41 records migration 41 if the database already has its
// changes. 00041 commits its own transaction (it can't run in goose's:
// foreign keys must be off) and goose records it with a separate write
// after that, so a process killed between the two leaves it applied but
// unrecorded. Running it again would fail on the column it adds, at this
// start and every later one. The column and the table rebuild are in one
// transaction, so the column says all of it is there. Of the other
// migrations that commit for themselves, 00013 can run twice, and 00008
// is older than any release (v0.1.0 shipped with 18).
func recordMigration41(db *sql.DB) error {
	// Creates the version table in a new database. Every start's first
	// access to the file, so its error isn't about migration 41.
	version, err := goose.EnsureDBVersion(db)
	if err != nil {
		return fmt.Errorf("sqlite: read schema version: %w", err)
	}
	if version != 40 {
		return nil
	}
	_, err = db.Exec(`INSERT INTO schema_migrations (version_id, is_applied)
		SELECT 41, 1 WHERE EXISTS (SELECT 1 FROM pragma_table_info('dispatches') WHERE name = 'one_shot')`)
	if err != nil {
		return fmt.Errorf("sqlite: record migration 41: %w", err)
	}
	return nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// Ping verifies the database connection is alive. It satisfies both
// registry.Store's implicit health contract and api/health's DB probe.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.PingContext(ctx); err != nil {
		return fmt.Errorf("sqlite: ping: %w", err)
	}
	return nil
}

func (s *Store) CreateTarget(ctx context.Context, t *registry.Target) error {
	allowed, err := marshalAllowedAgents(t.Policy.AllowedAgentTypes)
	if err != nil {
		return err
	}
	agentArgs, err := marshalAgentArgs(t.AgentArgs)
	if err != nil {
		return err
	}
	personas, err := marshalPersonas(t.Personas)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	t.ConnectionChangedAt = now
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO targets (id, name, kind, host, user, ssh_key_ref, workspace_root, permission_mode,
			purpose, allowed_agent_types, no_provision, no_shell, require_confirmation, relay, keep_idle_sessions, ssh_port, host_keys,
			ssh_proxy, created_at, updated_at, connection_changed_at, agent_args, personas)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Name, string(t.Kind), t.Host, t.User, t.SSHKeyRef, t.WorkspaceRoot, t.PermissionMode,
		t.Policy.Purpose, allowed, t.Policy.NoProvision, t.Policy.NoShell, t.Policy.RequireConfirmation, t.Policy.Relay,
		t.Policy.KeepIdleSessions, t.SSHPort, t.HostKeys,
		t.SSHProxy, t.CreatedAt, t.UpdatedAt, t.ConnectionChangedAt, agentArgs, personas,
	)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: target name %q already exists", registry.ErrConflict, t.Name)
	}
	if isTriggerErr(err, "no such ssh key") {
		return &registry.ConflictError{Reason: "no such SSH key"}
	}
	if err != nil {
		return fmt.Errorf("sqlite: create target: %w", err)
	}
	return nil
}

func (s *Store) GetTarget(ctx context.Context, id string) (*registry.Target, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT `+targetColumns+`
		FROM targets WHERE id = ?`, id)
	t, err := scanTarget(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: target %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get target: %w", err)
	}
	return t, nil
}

func (s *Store) ListTargets(ctx context.Context) ([]*registry.Target, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+targetColumns+`
		FROM targets ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list targets: %w", err)
	}
	defer rows.Close()

	var out []*registry.Target
	for rows.Next() {
		t, err := scanTarget(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list targets: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list targets: %w", err)
	}
	return out, nil
}

func (s *Store) UpdateTarget(ctx context.Context, t *registry.Target) error {
	allowed, err := marshalAllowedAgents(t.Policy.AllowedAgentTypes)
	if err != nil {
		return err
	}
	agentArgs, err := marshalAgentArgs(t.AgentArgs)
	if err != nil {
		return err
	}
	personas, err := marshalPersonas(t.Personas)
	if err != nil {
		return err
	}
	t.UpdatedAt = time.Now().UTC()
	// connection_changed_at moves only with what reaches the target
	// (LOOM-256); SET reads the row as it was.
	res, err := s.db.ExecContext(ctx, `
		UPDATE targets SET connection_changed_at = CASE WHEN kind IS NOT ? OR host IS NOT ? OR user IS NOT ?
				OR ssh_key_ref IS NOT ? OR workspace_root IS NOT ? OR ssh_port IS NOT ? OR ssh_proxy IS NOT ?
				THEN ? ELSE connection_changed_at END,
			name = ?, kind = ?, host = ?, user = ?, ssh_key_ref = ?, workspace_root = ?, permission_mode = ?,
			purpose = ?, allowed_agent_types = ?, no_provision = ?, no_shell = ?, require_confirmation = ?, relay = ?,
			keep_idle_sessions = ?, ssh_port = ?, ssh_proxy = ?, agent_args = ?, personas = ?, updated_at = ?
		WHERE id = ?`,
		string(t.Kind), t.Host, t.User, t.SSHKeyRef, t.WorkspaceRoot, t.SSHPort, t.SSHProxy, t.UpdatedAt,
		t.Name, string(t.Kind), t.Host, t.User, t.SSHKeyRef, t.WorkspaceRoot, t.PermissionMode,
		t.Policy.Purpose, allowed, t.Policy.NoProvision, t.Policy.NoShell, t.Policy.RequireConfirmation, t.Policy.Relay,
		t.Policy.KeepIdleSessions, t.SSHPort,
		t.SSHProxy, agentArgs, personas, t.UpdatedAt, t.ID,
	)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: target name %q already exists", registry.ErrConflict, t.Name)
	}
	if isTriggerErr(err, "no such ssh key") {
		return &registry.ConflictError{Reason: "no such SSH key"}
	}
	if err != nil {
		return fmt.Errorf("sqlite: update target: %w", err)
	}
	return requireRowAffected(res, "target", t.ID)
}

func (s *Store) SetTargetHostKeys(ctx context.Context, id, hostKeys string) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `UPDATE targets SET host_keys = ?, updated_at = ?, connection_changed_at = ? WHERE id = ?`,
		hostKeys, now, now, id)
	if err != nil {
		return fmt.Errorf("sqlite: set target host keys: %w", err)
	}
	return requireRowAffected(res, "target", id)
}

func (s *Store) DeleteTarget(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM targets WHERE id = ?`, id)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: target %q still has workspaces referencing it", registry.ErrConflict, id)
	}
	if err != nil {
		return fmt.Errorf("sqlite: delete target: %w", err)
	}
	return requireRowAffected(res, "target", id)
}

// SetTargetAgent upserts one agent CLI probe result (LOOM-71), with the
// auth check's details (LOOM-316). The turn and sign-in columns are only
// ever written by their own setters, never here.
func (s *Store) SetTargetAgent(ctx context.Context, a *registry.TargetAgent) error {
	if a.CheckedAt.IsZero() {
		a.CheckedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO target_agents (target_id, agent_type, available, path, version, auth_status, checked_at,
			auth_method, auth_plan, auth_expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (target_id, agent_type) DO UPDATE SET
			available = excluded.available, path = excluded.path, version = excluded.version,
			auth_status = excluded.auth_status, checked_at = excluded.checked_at,
			auth_method = excluded.auth_method, auth_plan = excluded.auth_plan,
			auth_expires_at = excluded.auth_expires_at`,
		a.TargetID, a.AgentType, a.Available, a.Path, a.Version, a.AuthStatus, a.CheckedAt,
		a.AuthMethod, a.AuthPlan, a.AuthExpiresAt,
	)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: target %q does not exist", registry.ErrConflict, a.TargetID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: set target agent: %w", err)
	}
	return nil
}

const targetAgentColumns = `target_id, agent_type, available, path, version, auth_status, checked_at,
	auth_method, auth_plan, auth_expires_at, sign_in_problem, sign_in_problem_at, limited_at, limit_resets,
	sign_in_session, sign_in_started_at`

func scanTargetAgent(row interface{ Scan(...any) error }) (*registry.TargetAgent, error) {
	var a registry.TargetAgent
	if err := row.Scan(&a.TargetID, &a.AgentType, &a.Available, &a.Path, &a.Version, &a.AuthStatus, &a.CheckedAt,
		&a.AuthMethod, &a.AuthPlan, &a.AuthExpiresAt, &a.SignInProblem, &a.SignInProblemAt, &a.LimitedAt, &a.LimitResets,
		&a.SignInSession, &a.SignInStartedAt); err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) ListTargetAgents(ctx context.Context, targetID string) ([]*registry.TargetAgent, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+targetAgentColumns+` FROM target_agents
		WHERE target_id = ? ORDER BY agent_type`, targetID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list target agents: %w", err)
	}
	defer rows.Close()

	out := []*registry.TargetAgent{}
	for rows.Next() {
		a, err := scanTargetAgent(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list target agents: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list target agents: %w", err)
	}
	return out, nil
}

// GetTargetAgent returns one probe result (LOOM-316).
func (s *Store) GetTargetAgent(ctx context.Context, targetID, agentType string) (*registry.TargetAgent, error) {
	a, err := scanTargetAgent(s.db.QueryRowContext(ctx, `SELECT `+targetAgentColumns+` FROM target_agents
		WHERE target_id = ? AND agent_type = ?`, targetID, agentType))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: agent %q on target %q", registry.ErrNotFound, agentType, targetID)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get target agent: %w", err)
	}
	return a, nil
}

// nullTime is t, or NULL for the zero time.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

// updateTargetAgent runs an UPDATE of one target_agents row (LOOM-316):
// no such row is ErrNotFound.
func (s *Store) updateTargetAgent(ctx context.Context, op, set, targetID, agentType string, args ...any) error {
	res, err := s.db.ExecContext(ctx, `UPDATE target_agents SET `+set+` WHERE target_id = ? AND agent_type = ?`,
		append(args, targetID, agentType)...)
	if err != nil {
		return fmt.Errorf("sqlite: %s: %w", op, err)
	}
	return requireRowAffected(res, "target agent", agentType+" on "+targetID)
}

// SetAgentSignInProblem records (or, with "", clears) the sign-in screen
// a turn stopped at (LOOM-316).
func (s *Store) SetAgentSignInProblem(ctx context.Context, targetID, agentType, problem string, at time.Time) error {
	if problem == "" {
		at = time.Time{}
	}
	return s.updateTargetAgent(ctx, "set agent sign-in problem", `sign_in_problem = ?, sign_in_problem_at = ?`,
		targetID, agentType, problem, nullTime(at))
}

// SetAgentRateLimit records (or, with a zero at, clears) the usage limit
// a turn hit (LOOM-316).
func (s *Store) SetAgentRateLimit(ctx context.Context, targetID, agentType string, at time.Time, resets string) error {
	if at.IsZero() {
		resets = ""
	}
	return s.updateTargetAgent(ctx, "set agent rate limit", `limited_at = ?, limit_resets = ?`,
		targetID, agentType, nullTime(at), resets)
}

// ClearAgentTurnIssues clears what turns saw before before (LOOM-316):
// the sign-in problem and the usage limit each only if observed before
// it, so a turn that finished normally never wipes what a later one saw.
// A row with nothing to clear, or none at all, is left as it is. One
// statement, run after every finished turn, that writes only when there
// is something to clear.
func (s *Store) ClearAgentTurnIssues(ctx context.Context, targetID, agentType string, before time.Time) error {
	before = before.UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE target_agents SET
			sign_in_problem = CASE WHEN sign_in_problem_at < ? THEN '' ELSE sign_in_problem END,
			sign_in_problem_at = CASE WHEN sign_in_problem_at < ? THEN NULL ELSE sign_in_problem_at END,
			limit_resets = CASE WHEN limited_at < ? THEN '' ELSE limit_resets END,
			limited_at = CASE WHEN limited_at < ? THEN NULL ELSE limited_at END
		WHERE target_id = ? AND agent_type = ? AND (sign_in_problem_at < ? OR limited_at < ?)`,
		before, before, before, before, targetID, agentType, before, before)
	if err != nil {
		return fmt.Errorf("sqlite: clear agent turn issues: %w", err)
	}
	return nil
}

// SetAgentSignInSession records (or, with "", clears) the sign-in session
// opened for the agent (LOOM-316).
func (s *Store) SetAgentSignInSession(ctx context.Context, targetID, agentType, session string, startedAt time.Time) error {
	if session == "" {
		startedAt = time.Time{}
	}
	return s.updateTargetAgent(ctx, "set agent sign-in session", `sign_in_session = ?, sign_in_started_at = ?`,
		targetID, agentType, session, nullTime(startedAt))
}

// SetTargetHealth upserts a target's latest health probe (LOOM-86).
func (s *Store) SetTargetHealth(ctx context.Context, h *registry.TargetHealth) error {
	if h.ProbedAt.IsZero() {
		h.ProbedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO target_health (target_id, reachable, error, latency_ms, tmux_version, disk_free_bytes, probed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (target_id) DO UPDATE SET
			reachable = excluded.reachable, error = excluded.error, latency_ms = excluded.latency_ms,
			tmux_version = excluded.tmux_version, disk_free_bytes = excluded.disk_free_bytes,
			probed_at = excluded.probed_at`,
		h.TargetID, h.Reachable, h.Error, h.Latency.Milliseconds(), h.TmuxVersion, h.DiskFreeBytes, h.ProbedAt,
	)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: target %q does not exist", registry.ErrConflict, h.TargetID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: set target health: %w", err)
	}
	return nil
}

const targetHealthColumns = `target_id, reachable, error, latency_ms, tmux_version, disk_free_bytes, probed_at`

func (s *Store) GetTargetHealth(ctx context.Context, targetID string) (*registry.TargetHealth, error) {
	h, err := scanTargetHealth(s.db.QueryRowContext(ctx,
		`SELECT `+targetHealthColumns+` FROM target_health WHERE target_id = ?`, targetID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: health of target %q", registry.ErrNotFound, targetID)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get target health: %w", err)
	}
	return h, nil
}

func (s *Store) ListTargetHealth(ctx context.Context) ([]*registry.TargetHealth, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+targetHealthColumns+` FROM target_health`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list target health: %w", err)
	}
	defer rows.Close()
	out := []*registry.TargetHealth{}
	for rows.Next() {
		h, err := scanTargetHealth(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list target health: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list target health: %w", err)
	}
	return out, nil
}

func scanTargetHealth(row rowScanner) (*registry.TargetHealth, error) {
	var h registry.TargetHealth
	var latencyMS int64
	if err := row.Scan(&h.TargetID, &h.Reachable, &h.Error, &latencyMS, &h.TmuxVersion, &h.DiskFreeBytes, &h.ProbedAt); err != nil {
		return nil, err
	}
	h.Latency = time.Duration(latencyMS) * time.Millisecond
	return &h, nil
}

func (s *Store) CreateWorkspace(ctx context.Context, w *registry.Workspace) error {
	now := time.Now().UTC()
	w.CreatedAt = now
	w.UpdatedAt = now
	tags, err := json.Marshal(w.Tags)
	if err != nil {
		return fmt.Errorf("sqlite: marshal tags: %w", err)
	}
	caps, err := json.Marshal(w.Capabilities)
	if err != nil {
		return fmt.Errorf("sqlite: marshal capabilities: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO workspaces (
			id, name, path, target_id, git_remote, tags, description, capabilities,
			status, is_dynamic, last_used_at, rolling_summary, status_reason, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		w.ID, w.Name, w.Path, w.TargetID, w.GitRemote, string(tags), w.Description, string(caps),
		string(w.Status), w.IsDynamic, w.LastUsedAt, w.RollingSummary, w.StatusReason, w.CreatedAt, w.UpdatedAt,
	)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: workspace name %q already exists", registry.ErrConflict, w.Name)
	}
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: target %q does not exist", registry.ErrConflict, w.TargetID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create workspace: %w", err)
	}
	return nil
}

const workspaceColumns = `
	id, name, path, target_id, git_remote, tags, description, capabilities,
	status, is_dynamic, last_used_at, rolling_summary, status_reason, created_at, updated_at`

func (s *Store) GetWorkspace(ctx context.Context, id string) (*registry.Workspace, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+workspaceColumns+` FROM workspaces WHERE id = ?`, id)
	w, err := scanWorkspace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: workspace %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get workspace: %w", err)
	}
	return w, nil
}

func (s *Store) GetWorkspaceByName(ctx context.Context, name string) (*registry.Workspace, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+workspaceColumns+` FROM workspaces WHERE name = ?`, name)
	w, err := scanWorkspace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: workspace %q", registry.ErrNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get workspace by name: %w", err)
	}
	return w, nil
}

func (s *Store) ListWorkspaces(ctx context.Context) ([]*registry.Workspace, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+workspaceColumns+` FROM workspaces ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list workspaces: %w", err)
	}
	defer rows.Close()

	var out []*registry.Workspace
	for rows.Next() {
		w, err := scanWorkspace(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list workspaces: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list workspaces: %w", err)
	}
	return out, nil
}

func (s *Store) UpdateWorkspace(ctx context.Context, w *registry.Workspace) error {
	return updateWorkspace(ctx, s.db, w)
}

// updateWorkspace writes w on q: the pool, or UpdateWorkspaceIf's transaction.
func updateWorkspace(ctx context.Context, q querier, w *registry.Workspace) error {
	w.UpdatedAt = time.Now().UTC()
	tags, err := json.Marshal(w.Tags)
	if err != nil {
		return fmt.Errorf("sqlite: marshal tags: %w", err)
	}
	caps, err := json.Marshal(w.Capabilities)
	if err != nil {
		return fmt.Errorf("sqlite: marshal capabilities: %w", err)
	}
	res, err := q.ExecContext(ctx, `
		UPDATE workspaces SET
			name = ?, path = ?, target_id = ?, git_remote = ?, tags = ?, description = ?,
			capabilities = ?, status = ?, is_dynamic = ?, last_used_at = ?, status_reason = ?, updated_at = ?
		WHERE id = ?`,
		w.Name, w.Path, w.TargetID, w.GitRemote, string(tags), w.Description,
		string(caps), string(w.Status), w.IsDynamic, w.LastUsedAt, w.StatusReason, w.UpdatedAt, w.ID,
	)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: workspace name %q already exists", registry.ErrConflict, w.Name)
	}
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: target %q does not exist", registry.ErrConflict, w.TargetID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: update workspace: %w", err)
	}
	return requireRowAffected(res, "workspace", w.ID)
}

// UpdateWorkspaceIf reads workspace id, lets apply check and change it,
// and writes it back, all in one transaction (LOOM-318). The pool opens
// transactions with _txlock=immediate, so no other write lands between
// the read and the write: a check in apply (its status, its LastUsedAt)
// holds for the write. An error from apply aborts with nothing written
// and is returned as it is.
func (s *Store) UpdateWorkspaceIf(ctx context.Context, id string, apply func(*registry.Workspace) error) error {
	return s.updateWorkspaceIf(ctx, id, false, func(w *registry.Workspace, _ []*registry.Task) error { return apply(w) })
}

// UpdateWorkspaceIfWithTasks is UpdateWorkspaceIf with the workspace's
// tasks, read in its transaction, handed to apply too (LOOM-325).
func (s *Store) UpdateWorkspaceIfWithTasks(ctx context.Context, id string, apply func(*registry.Workspace, []*registry.Task) error) error {
	return s.updateWorkspaceIf(ctx, id, true, apply)
}

func (s *Store) updateWorkspaceIf(ctx context.Context, id string, withTasks bool, apply func(*registry.Workspace, []*registry.Task) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: update workspace: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	w, err := scanWorkspace(tx.QueryRowContext(ctx, `SELECT `+workspaceColumns+` FROM workspaces WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: workspace %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("sqlite: get workspace: %w", err)
	}
	var tasks []*registry.Task
	if withTasks {
		if tasks, err = listTasksByWorkspace(ctx, tx, id); err != nil {
			return err
		}
		if s.afterTasksRead != nil {
			s.afterTasksRead()
		}
	}
	if err := apply(w, tasks); err != nil {
		return err
	}
	if err := updateWorkspace(ctx, tx, w); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: update workspace: %w", err)
	}
	return nil
}

// SetWorkspaceRollingSummary is the only way to change rolling_summary: a
// direct SET, never an append, so "replace not accumulate" (design spec §2)
// can't be violated by a caller building its own UPDATE.
func (s *Store) SetWorkspaceRollingSummary(ctx context.Context, id, summary string) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE workspaces SET rolling_summary = ?, updated_at = ? WHERE id = ?`,
		summary, time.Now().UTC(), id,
	)
	if err != nil {
		return fmt.Errorf("sqlite: set workspace rolling summary: %w", err)
	}
	return requireRowAffected(res, "workspace", id)
}

func (s *Store) DeleteWorkspace(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM workspaces WHERE id = ?`, id)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: workspace %q still has tasks referencing it", registry.ErrConflict, id)
	}
	if err != nil {
		return fmt.Errorf("sqlite: delete workspace: %w", err)
	}
	return requireRowAffected(res, "workspace", id)
}

func (s *Store) DeleteWorkspaceAndTasks(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: delete workspace and tasks: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := deleteTasks(ctx, tx, `workspace_id = ?`, id); err != nil {
		return fmt.Errorf("sqlite: delete workspace tasks: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM workspaces WHERE id = ?`, id)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: workspace %q still has credentials scoped to it", registry.ErrConflict, id)
	}
	if err != nil {
		return fmt.Errorf("sqlite: delete workspace: %w", err)
	}
	if err := requireRowAffected(res, "workspace", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: delete workspace and tasks: %w", err)
	}
	return nil
}

func scanWorkspace(row rowScanner) (*registry.Workspace, error) {
	var w registry.Workspace
	var status, tags, caps string
	if err := row.Scan(
		&w.ID, &w.Name, &w.Path, &w.TargetID, &w.GitRemote, &tags, &w.Description, &caps,
		&status, &w.IsDynamic, &w.LastUsedAt, &w.RollingSummary, &w.StatusReason, &w.CreatedAt, &w.UpdatedAt,
	); err != nil {
		return nil, err
	}
	w.Status = registry.WorkspaceStatus(status)
	if err := json.Unmarshal([]byte(tags), &w.Tags); err != nil {
		return nil, fmt.Errorf("unmarshal tags: %w", err)
	}
	if err := json.Unmarshal([]byte(caps), &w.Capabilities); err != nil {
		return nil, fmt.Errorf("unmarshal capabilities: %w", err)
	}
	return &w, nil
}

func (s *Store) CreateTask(ctx context.Context, t *registry.Task) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: create task: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Read once the transaction has the write lock, so the last task
	// written is the newest (recordTaskWait).
	now := time.Now().UTC()
	t.CreatedAt = now
	t.UpdatedAt = now
	_, err = tx.ExecContext(ctx, `
		INSERT INTO tasks (
			id, workspace_id, kind, agent_type, tmux_session, status, conversation_id,
			created_at, updated_at, started_at, completed_at, reaped_at, command, exit_code,
			failure_reason, error_class, output_tail, attention, agent_model, agent_effort, persona, output
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.WorkspaceID, string(t.Kind), t.AgentType, t.TmuxSession, string(t.Status), t.ConversationID,
		t.CreatedAt, t.UpdatedAt, t.StartedAt, t.CompletedAt, t.ReapedAt, t.Command, t.ExitCode,
		t.FailureReason, string(t.ErrorClass), t.OutputTail, attentionJSON(t.Attention), t.AgentArgs.Model, t.AgentArgs.Effort,
		t.Persona, t.Output,
	)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: workspace %q does not exist", registry.ErrConflict, t.WorkspaceID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create task: %w", err)
	}
	if err := recordTaskWait(ctx, tx, t.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: create task: %w", err)
	}
	return nil
}

const taskColumns = `
	id, workspace_id, kind, agent_type, tmux_session, status, conversation_id,
	created_at, updated_at, started_at, completed_at, reaped_at, command, exit_code,
	failure_reason, error_class, output_tail, attention, agent_model, agent_effort, persona, output`

func (s *Store) GetTask(ctx context.Context, id string) (*registry.Task, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	task, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: task %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get task: %w", err)
	}
	return task, nil
}

func (s *Store) ListTasksByWorkspace(ctx context.Context, workspaceID string) ([]*registry.Task, error) {
	return listTasksByWorkspace(ctx, s.db, workspaceID)
}

// listTasksByWorkspace lists workspaceID's tasks on q: the pool, or
// UpdateWorkspaceIfWithTasks's transaction.
func listTasksByWorkspace(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, workspaceID string) ([]*registry.Task, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id = ? ORDER BY created_at`, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list tasks by workspace: %w", err)
	}
	defer rows.Close()

	var out []*registry.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list tasks by workspace: %w", err)
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list tasks by workspace: %w", err)
	}
	return out, nil
}

func (s *Store) SetTaskReapedAt(ctx context.Context, id string, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET reaped_at = ? WHERE id = ?`, at, id)
	if err != nil {
		return fmt.Errorf("sqlite: set task reaped_at: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("sqlite: set task reaped_at: %w", err)
	} else if n == 0 {
		return fmt.Errorf("%w: task %q", registry.ErrNotFound, id)
	}
	return nil
}

func (s *Store) UpdateTask(ctx context.Context, t *registry.Task) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: update task: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	t.UpdatedAt = time.Now().UTC() // with the write lock: see CreateTask
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks SET
			kind = ?, agent_type = ?, tmux_session = ?, status = ?, conversation_id = ?,
			updated_at = ?, started_at = ?, completed_at = ?, reaped_at = ?, command = ?, exit_code = ?,
			failure_reason = ?, error_class = ?, output_tail = ?, attention = ?, output = ?
		WHERE id = ?`,
		string(t.Kind), t.AgentType, t.TmuxSession, string(t.Status), t.ConversationID,
		t.UpdatedAt, t.StartedAt, t.CompletedAt, t.ReapedAt, t.Command, t.ExitCode,
		t.FailureReason, string(t.ErrorClass), t.OutputTail, attentionJSON(t.Attention), t.Output, t.ID,
	)
	if err != nil {
		return fmt.Errorf("sqlite: update task: %w", err)
	}
	if err := requireRowAffected(res, "task", t.ID); err != nil {
		return err
	}
	if err := recordTaskWait(ctx, tx, t.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: update task: %w", err)
	}
	return nil
}

// TransitionTask is one UPDATE guarded by the status, so the check and
// the write can't be split by another writer.
func (s *Store) TransitionTask(ctx context.Context, t *registry.Task, from registry.TaskStatus) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("sqlite: transition task: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	updatedAt := t.UpdatedAt
	applied, err := transitionTask(ctx, tx, t, from)
	if err != nil {
		return false, err
	}
	if applied {
		if err := tx.Commit(); err != nil {
			t.UpdatedAt = updatedAt
			return false, fmt.Errorf("sqlite: transition task: %w", err)
		}
	} else {
		_ = tx.Rollback()
		if _, err := s.GetTask(ctx, t.ID); err != nil {
			return false, err
		}
	}
	return applied, nil
}

// transitionTask is TransitionTask's guarded UPDATE in tx, with the wait
// it opens or closes; it doesn't tell an unknown task from a changed
// status.
func transitionTask(ctx context.Context, tx *sql.Tx, t *registry.Task, from registry.TaskStatus) (bool, error) {
	updatedAt := time.Now().UTC()
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks SET
			status = ?, updated_at = ?, completed_at = ?, exit_code = ?,
			failure_reason = ?, error_class = ?, output_tail = ?, attention = ?, output = ?
		WHERE id = ? AND status = ?`,
		string(t.Status), updatedAt, t.CompletedAt, t.ExitCode,
		t.FailureReason, string(t.ErrorClass), t.OutputTail, attentionJSON(t.Attention), t.Output, t.ID, string(from),
	)
	if err != nil {
		return false, fmt.Errorf("sqlite: transition task: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("sqlite: transition task: %w", err)
	}
	if n == 0 {
		return false, nil
	}
	if err := recordTaskWait(ctx, tx, t.ID); err != nil {
		return false, err
	}
	t.UpdatedAt = updatedAt
	return true, nil
}

func (s *Store) DeleteTask(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: delete task: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	n, err := deleteTasks(ctx, tx, `id = ?`, id)
	if err != nil {
		return fmt.Errorf("sqlite: delete task: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: task %q", registry.ErrNotFound, id)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: delete task: %w", err)
	}
	return nil
}

// CreateTaskTurn records one turn of a task (LOOM-91).
func (s *Store) CreateTaskTurn(ctx context.Context, t *registry.TaskTurn) error {
	t.CreatedAt = time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO task_turns (id, task_id, user_message, agent_message, pane, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		t.ID, t.TaskID, t.UserMessage, t.AgentMessage, t.Pane, t.CreatedAt,
	)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: task %q does not exist", registry.ErrConflict, t.TaskID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create task turn: %w", err)
	}
	return nil
}

func (s *Store) ListTaskTurns(ctx context.Context, taskID string) ([]*registry.TaskTurn, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, task_id, user_message, agent_message, pane, created_at FROM task_turns
		WHERE task_id = ? ORDER BY created_at, rowid`, taskID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list task turns: %w", err)
	}
	defer rows.Close()
	out := []*registry.TaskTurn{}
	for rows.Next() {
		var t registry.TaskTurn
		if err := rows.Scan(&t.ID, &t.TaskID, &t.UserMessage, &t.AgentMessage, &t.Pane, &t.CreatedAt); err != nil {
			return nil, fmt.Errorf("sqlite: list task turns: %w", err)
		}
		out = append(out, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list task turns: %w", err)
	}
	return out, nil
}

func (s *Store) ListTaskTurnsPage(ctx context.Context, taskID, beforeID string, limit int) ([]*registry.TaskTurn, bool, error) {
	query := `SELECT id, task_id, user_message, agent_message, pane, created_at FROM task_turns WHERE task_id = ?`
	args := []any{taskID}
	if beforeID != "" {
		var at time.Time
		var rowid int64
		err := s.db.QueryRowContext(ctx, `SELECT created_at, rowid FROM task_turns WHERE id = ? AND task_id = ?`,
			beforeID, taskID).Scan(&at, &rowid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, fmt.Errorf("%w: turn %q of task %q", registry.ErrNotFound, beforeID, taskID)
		}
		if err != nil {
			return nil, false, fmt.Errorf("sqlite: list task turns page: %w", err)
		}
		query += ` AND (created_at, rowid) < (?, ?)`
		args = append(args, at, rowid)
	}
	// One more than asked says whether there are more.
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("sqlite: list task turns page: %w", err)
	}
	defer rows.Close()
	out := []*registry.TaskTurn{}
	for rows.Next() {
		var t registry.TaskTurn
		if err := rows.Scan(&t.ID, &t.TaskID, &t.UserMessage, &t.AgentMessage, &t.Pane, &t.CreatedAt); err != nil {
			return nil, false, fmt.Errorf("sqlite: list task turns page: %w", err)
		}
		out = append(out, &t)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("sqlite: list task turns page: %w", err)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	slices.Reverse(out)
	return out, more, nil
}

func (s *Store) DeleteTaskTurnsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM task_turns WHERE created_at < ?`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("sqlite: delete task turns: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: delete task turns: %w", err)
	}
	return int(n), nil
}

func (s *Store) ListTasksByConversation(ctx context.Context, conversationID string) ([]*registry.Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE conversation_id = ? ORDER BY created_at, rowid`, conversationID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list tasks by conversation: %w", err)
	}
	defer rows.Close()

	out := make([]*registry.Task, 0)
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list tasks by conversation: %w", err)
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list tasks by conversation: %w", err)
	}
	return out, nil
}

func (s *Store) ListTasks(ctx context.Context) ([]*registry.Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list tasks: %w", err)
	}
	defer rows.Close()

	var out []*registry.Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list tasks: %w", err)
		}
		out = append(out, task)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list tasks: %w", err)
	}
	return out, nil
}

func scanTask(row rowScanner) (*registry.Task, error) {
	var t registry.Task
	var kind, status, errorClass, attention string
	if err := row.Scan(
		&t.ID, &t.WorkspaceID, &kind, &t.AgentType, &t.TmuxSession, &status, &t.ConversationID,
		&t.CreatedAt, &t.UpdatedAt, &t.StartedAt, &t.CompletedAt, &t.ReapedAt, &t.Command, &t.ExitCode,
		&t.FailureReason, &errorClass, &t.OutputTail, &attention, &t.AgentArgs.Model, &t.AgentArgs.Effort,
		&t.Persona, &t.Output,
	); err != nil {
		return nil, err
	}
	if attention != "" {
		t.Attention = new(registry.Attention)
		if err := json.Unmarshal([]byte(attention), t.Attention); err != nil {
			return nil, fmt.Errorf("task %q attention: %w", t.ID, err)
		}
	}
	t.ErrorClass = registry.ErrorClass(errorClass)
	t.Kind = registry.TaskKind(kind)
	t.Status = registry.TaskStatus(status)
	return &t, nil
}

// attentionJSON is how a task's Attention is stored: JSON, or empty for
// none.
func attentionJSON(a *registry.Attention) string {
	if a == nil {
		return ""
	}
	b, err := json.Marshal(a)
	if err != nil {
		// Only plain strings and ints: Marshal can't fail.
		panic(err)
	}
	return string(b)
}

func (s *Store) CreateMessage(ctx context.Context, m *registry.Message) error {
	m.CreatedAt = time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (id, conversation_id, task_id, dispatch_id, origin, origin_target_id, role, content, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.ConversationID, nullIfEmpty(m.TaskID), nullIfEmpty(m.DispatchID), m.Origin, m.OriginTargetID, string(m.Role),
		m.Content, m.CreatedAt,
	)
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: task %q or dispatch %q does not exist", registry.ErrConflict, m.TaskID, m.DispatchID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create message: %w", err)
	}
	return nil
}

const messageColumns = `id, conversation_id, task_id, dispatch_id, origin, origin_target_id, role, content, created_at`

// ListMessagesAfter uses the rowid as the cursor: messages are
// append-only, so a later insert always has a larger rowid, and an
// afterID that's gone counts as none (everything is returned).
func (s *Store) ListMessagesAfter(ctx context.Context, conversationID, afterID string) ([]*registry.Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE conversation_id = ?
		  AND rowid > COALESCE((SELECT rowid FROM messages WHERE id = ? AND conversation_id = ?), 0)
		ORDER BY rowid`, conversationID, afterID, conversationID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list messages after: %w", err)
	}
	defer rows.Close()

	out := make([]*registry.Message, 0)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list messages after: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list messages after: %w", err)
	}
	return out, nil
}

// ListMessagesByConversation orders by created_at then the table's
// implicit rowid — the rowid tiebreak guarantees insertion order even
// when two messages in the same turn (a user message immediately
// followed by its assistant reply) land on a created_at value with
// insufficient resolution to distinguish them on its own.
func (s *Store) ListMessagesByConversation(ctx context.Context, conversationID string) ([]*registry.Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+messageColumns+` FROM messages
		WHERE conversation_id = ?
		ORDER BY created_at, rowid`, conversationID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list messages by conversation: %w", err)
	}
	defer rows.Close()

	out := make([]*registry.Message, 0)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list messages by conversation: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list messages by conversation: %w", err)
	}
	return out, nil
}

// ListConversationActivity takes each conversation's most recently
// inserted message by rowid rather than MAX(created_at): created_at is
// stored as driver-formatted text, where a lexical MAX can misorder
// timestamps with differently trimmed fractional seconds. Messages are
// append-only and stamped with the current time on insert, so the
// highest rowid is the latest message.
func (s *Store) ListConversationActivity(ctx context.Context) ([]*registry.ConversationActivity, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT conversation_id, created_at FROM messages
		WHERE rowid IN (SELECT MAX(rowid) FROM messages GROUP BY conversation_id)`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list conversation activity: %w", err)
	}
	defer rows.Close()

	out := make([]*registry.ConversationActivity, 0)
	for rows.Next() {
		var a registry.ConversationActivity
		if err := rows.Scan(&a.ConversationID, &a.LastMessageAt); err != nil {
			return nil, fmt.Errorf("sqlite: list conversation activity: %w", err)
		}
		out = append(out, &a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list conversation activity: %w", err)
	}
	return out, nil
}

func scanMessage(row rowScanner) (*registry.Message, error) {
	var m registry.Message
	var taskID, dispatchID sql.NullString
	var role string
	if err := row.Scan(&m.ID, &m.ConversationID, &taskID, &dispatchID, &m.Origin, &m.OriginTargetID, &role, &m.Content, &m.CreatedAt); err != nil {
		return nil, err
	}
	m.TaskID = taskID.String
	m.DispatchID = dispatchID.String
	m.Role = registry.MessageRole(role)
	return &m, nil
}

func (s *Store) CreateCredential(ctx context.Context, c *registry.Credential) error {
	if s.masterKey == nil {
		return fmt.Errorf("sqlite: no master key configured (see WithMasterKey); cannot create credential")
	}
	now := time.Now().UTC()
	c.CreatedAt = now
	c.UpdatedAt = now

	ciphertext, err := seal(s.masterKey, []byte(c.Value), credentialAAD(c.ID, c.WorkspaceID, c.TargetID, c.AgentType))
	if err != nil {
		return fmt.Errorf("sqlite: encrypt credential: %w", err)
	}
	if c.WorkspaceID != "" && c.TargetID != "" {
		// Both scopes: the workspace lives on one target, and a credential
		// for it on another could never apply.
		var wsTarget sql.NullString
		err := s.db.QueryRowContext(ctx, `SELECT target_id FROM workspaces WHERE id = ?`, c.WorkspaceID).Scan(&wsTarget)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// The insert's foreign key reports it.
		case err != nil:
			return fmt.Errorf("sqlite: create credential: %w", err)
		case wsTarget.String != c.TargetID:
			return fmt.Errorf("%w: workspace %q is on another target than %q", registry.ErrConflict, c.WorkspaceID, c.TargetID)
		}
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO credentials (id, name, workspace_id, target_id, agent_type, ciphertext, seal_version, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Name, nullIfEmpty(c.WorkspaceID), nullIfEmpty(c.TargetID), c.AgentType, ciphertext, credentialSealVersion, c.CreatedAt, c.UpdatedAt,
	)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: credential %q already exists at this scope", registry.ErrConflict, c.Name)
	}
	if isForeignKeyConstraintErr(err) {
		return fmt.Errorf("%w: workspace %q or target %q does not exist", registry.ErrConflict, c.WorkspaceID, c.TargetID)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create credential: %w", err)
	}
	return nil
}

const credentialColumns = `
	id, name, workspace_id, target_id, agent_type, ciphertext, seal_version, created_at, updated_at`

// credentialSealVersion is what a credential's value is bound to when
// sealed today (a row's seal_version): 0 was nothing (before LOOM-175),
// 1 its row id (LOOM-175), 2 its row id and scope: workspace, target and
// agent type (LOOM-192).
const credentialSealVersion = 2

// credentialAAD is the additional data a credential's value is sealed
// with: its row id, workspace_id, target_id and agent_type (LOOM-192),
// so the ciphertext opens only on that row at that scope. Each field is
// length-prefixed, so no two different (id, workspace, target, agent
// type) tuples encode alike.
func credentialAAD(id, workspaceID, targetID, agentType string) []byte {
	aad := []byte("credential/v2")
	for _, f := range []string{id, workspaceID, targetID, agentType} {
		aad = binary.BigEndian.AppendUint32(aad, uint32(len(f)))
		aad = append(aad, f...)
	}
	return aad
}

// legacyCredentialAAD is the additional data a row of an older
// seal_version was sealed with, for resealCredentials to open it.
func legacyCredentialAAD(version int, id string) []byte {
	if version == 1 {
		return []byte("credential:" + id) // LOOM-175: the row id alone
	}
	return nil
}

// resealCredentials re-seals, bound to their row ids and scopes, the
// credentials sealed by an older release (seal_version below
// credentialSealVersion). Open runs it when it has the master key. Once
// every row is re-sealed it records that in vault_reseal, and from then
// on returns without scanning the vault: nothing the store writes is
// sealed the old way, and a row set back behind its back isn't read
// (scanCredential). A row the key doesn't open (the wrong key) is left as
// it is and the re-seal isn't recorded: the row can't be read either
// way, and the right key re-seals it at a later Open.
func (s *Store) resealCredentials(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: reseal credentials: %w", err)
	}
	defer tx.Rollback()
	var done int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM vault_reseal WHERE seal_version = ?`,
		credentialSealVersion).Scan(&done); err != nil {
		return fmt.Errorf("sqlite: reseal credentials: %w", err)
	}
	if done > 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, workspace_id, target_id, agent_type, ciphertext, seal_version
		FROM credentials WHERE seal_version < ?`, credentialSealVersion)
	if err != nil {
		return fmt.Errorf("sqlite: reseal credentials: %w", err)
	}
	type resealedRow struct {
		ciphertext []byte
		version    int
	}
	resealed := map[string]resealedRow{}
	unopened := 0
	for rows.Next() {
		var id, agentType string
		var workspaceID, targetID sql.NullString
		var ciphertext []byte
		var version int
		if err := rows.Scan(&id, &workspaceID, &targetID, &agentType, &ciphertext, &version); err != nil {
			rows.Close()
			return fmt.Errorf("sqlite: reseal credentials: %w", err)
		}
		plaintext, err := open(s.masterKey, ciphertext, legacyCredentialAAD(version, id))
		if err != nil {
			unopened++
			continue
		}
		sealed, err := seal(s.masterKey, plaintext, credentialAAD(id, workspaceID.String, targetID.String, agentType))
		if err != nil {
			rows.Close()
			return fmt.Errorf("sqlite: reseal credential %q: %w", id, err)
		}
		resealed[id] = resealedRow{sealed, version}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlite: reseal credentials: %w", err)
	}
	for id, r := range resealed {
		if _, err := tx.ExecContext(ctx, `UPDATE credentials SET ciphertext = ?, seal_version = ? WHERE id = ? AND seal_version = ?`,
			r.ciphertext, credentialSealVersion, id, r.version); err != nil {
			return fmt.Errorf("sqlite: reseal credential %q: %w", id, err)
		}
	}
	if unopened == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO vault_reseal (seal_version, done_at) VALUES (?, ?)`,
			credentialSealVersion, time.Now().UTC()); err != nil {
			return fmt.Errorf("sqlite: record credential reseal: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: reseal credentials: %w", err)
	}
	return nil
}

func (s *Store) GetCredential(ctx context.Context, id string) (*registry.Credential, error) {
	if s.masterKey == nil {
		return nil, fmt.Errorf("sqlite: no master key configured (see WithMasterKey); cannot read credential")
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+credentialColumns+` FROM credentials WHERE id = ?`, id)
	c, err := scanCredential(row, s.masterKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: credential %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get credential: %w", err)
	}
	return c, nil
}

func (s *Store) ListCredentials(ctx context.Context) ([]*registry.Credential, error) {
	if s.masterKey == nil {
		return nil, fmt.Errorf("sqlite: no master key configured (see WithMasterKey); cannot list credentials")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+credentialColumns+` FROM credentials ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list credentials: %w", err)
	}
	defer rows.Close()

	var out []*registry.Credential
	for rows.Next() {
		c, err := scanCredential(rows, s.masterKey)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list credentials: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list credentials: %w", err)
	}
	return out, nil
}

func (s *Store) DeleteCredential(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM credentials WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("sqlite: delete credential: %w", err)
	}
	return requireRowAffected(res, "credential", id)
}

func (s *Store) ListCredentialInfo(ctx context.Context) ([]*registry.Credential, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, workspace_id, target_id, agent_type, created_at, updated_at FROM credentials ORDER BY name, id`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list credential info: %w", err)
	}
	defer rows.Close()
	out := []*registry.Credential{}
	for rows.Next() {
		var c registry.Credential
		var workspaceID, targetID sql.NullString
		if err := rows.Scan(&c.ID, &c.Name, &workspaceID, &targetID, &c.AgentType, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("sqlite: list credential info: %w", err)
		}
		c.WorkspaceID, c.TargetID = workspaceID.String, targetID.String
		out = append(out, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list credential info: %w", err)
	}
	return out, nil
}

func (s *Store) SetCredentialValue(ctx context.Context, id, value string) error {
	if s.masterKey == nil {
		return fmt.Errorf("sqlite: no master key configured (see WithMasterKey); cannot set credential")
	}
	var workspaceID, targetID sql.NullString
	var agentType string
	err := s.db.QueryRowContext(ctx, `SELECT workspace_id, target_id, agent_type FROM credentials WHERE id = ?`, id).Scan(&workspaceID, &targetID, &agentType)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: credential %q", registry.ErrNotFound, id)
	}
	if err != nil {
		return fmt.Errorf("sqlite: set credential value: %w", err)
	}
	ciphertext, err := seal(s.masterKey, []byte(value), credentialAAD(id, workspaceID.String, targetID.String, agentType))
	if err != nil {
		return fmt.Errorf("sqlite: encrypt credential: %w", err)
	}
	// The scope it was sealed to is in the WHERE, so a row whose scope
	// changed in between isn't given a value bound to the old one.
	res, err := s.db.ExecContext(ctx, `UPDATE credentials SET ciphertext = ?, seal_version = ?, updated_at = ?
		WHERE id = ? AND workspace_id IS ? AND target_id IS ? AND agent_type = ?`,
		ciphertext, credentialSealVersion, time.Now().UTC(), id, workspaceID, targetID, agentType)
	if err != nil {
		return fmt.Errorf("sqlite: set credential value: %w", err)
	}
	return requireRowAffected(res, "credential", id)
}

func scanCredential(row rowScanner, key []byte) (*registry.Credential, error) {
	var c registry.Credential
	var workspaceID, targetID sql.NullString
	var ciphertext []byte
	var sealVersion int
	if err := row.Scan(&c.ID, &c.Name, &workspaceID, &targetID, &c.AgentType, &ciphertext, &sealVersion, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	c.WorkspaceID, c.TargetID = workspaceID.String, targetID.String
	if sealVersion != credentialSealVersion {
		// Open re-seals every row its key opens, so one still sealed
		// the old way was sealed under another key, or written behind
		// the store's back: not read without its binding (LOOM-175,
		// LOOM-192).
		return nil, fmt.Errorf("decrypt credential %q: not sealed to its row and scope (written under another master key?)", c.ID)
	}
	plaintext, err := open(key, ciphertext, credentialAAD(c.ID, c.WorkspaceID, c.TargetID, c.AgentType))
	if err != nil {
		return nil, fmt.Errorf("decrypt credential %q: %w", c.ID, err)
	}
	c.Value = string(plaintext)
	return &c, nil
}

func (s *Store) CreateSession(ctx context.Context, sess *registry.Session) error {
	now := time.Now().UTC()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.LastUsedAt.IsZero() {
		sess.LastUsedAt = now
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (id, token_hash, created_at, last_used_at, label, client_kind, origin)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.TokenHash, sess.CreatedAt, sess.LastUsedAt, sess.Label, sess.ClientKind, sess.Origin,
	)
	if isUniqueConstraintErr(err) {
		return fmt.Errorf("%w: session with this token already exists", registry.ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("sqlite: create session: %w", err)
	}
	return nil
}

const sessionColumns = `id, token_hash, created_at, last_used_at, label, client_kind, origin`

func (s *Store) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*registry.Session, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+sessionColumns+` FROM sessions WHERE token_hash = ?`, tokenHash)
	sess, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: session", registry.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: get session: %w", err)
	}
	return sess, nil
}

func (s *Store) ListSessions(ctx context.Context) ([]*registry.Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+sessionColumns+` FROM sessions ORDER BY last_used_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list sessions: %w", err)
	}
	defer rows.Close()

	var out []*registry.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("sqlite: list sessions: %w", err)
		}
		out = append(out, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list sessions: %w", err)
	}
	return out, nil
}

func (s *Store) TouchSession(ctx context.Context, id string, lastUsedAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_used_at = ? WHERE id = ?`, lastUsedAt.UTC(), id)
	if err != nil {
		return fmt.Errorf("sqlite: touch session: %w", err)
	}
	return requireRowAffected(res, "session", id)
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("sqlite: delete session: %w", err)
	}
	return requireRowAffected(res, "session", id)
}

func (s *Store) DeleteSessionsExpiredBefore(ctx context.Context, lastUsedBefore, createdBefore time.Time) (int, error) {
	where, args := `last_used_at < ?`, []any{lastUsedBefore.UTC()}
	if !createdBefore.IsZero() {
		where += ` OR created_at < ?`
		args = append(args, createdBefore.UTC())
	}
	n, err := s.deleteInBatches(ctx, "sessions", where, args...)
	if err != nil {
		return n, fmt.Errorf("sqlite: delete expired sessions: %w", err)
	}
	return n, nil
}

// defaultRetentionBatch is how many rows a retention delete removes per
// transaction (LOOM-193): small enough that the write lock is held
// briefly, so requests and dispatches writing meanwhile wait for one
// chunk, not for months of history (a dispatch's delete also clears its
// messages' dispatch_id).
const defaultRetentionBatch = 500

// deleteInBatches deletes table's rows matching where (with args), at
// most s.retentionBatch per statement, each its own transaction, until a
// chunk comes back short. It checks ctx between chunks, and returns how
// many rows it deleted, including when it stops on an error.
func (s *Store) deleteInBatches(ctx context.Context, table, where string, args ...any) (int, error) {
	query := `DELETE FROM ` + table + ` WHERE rowid IN (SELECT rowid FROM ` + table + ` WHERE ` + where + ` LIMIT ?)`
	args = append(args, s.retentionBatch)
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		res, err := s.db.ExecContext(ctx, query, args...)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += int(n)
		if s.afterRetentionChunk != nil {
			s.afterRetentionChunk(table, int(n))
		}
		if int(n) < s.retentionBatch {
			return total, nil
		}
	}
}

func scanSession(row rowScanner) (*registry.Session, error) {
	var sess registry.Session
	if err := row.Scan(&sess.ID, &sess.TokenHash, &sess.CreatedAt, &sess.LastUsedAt, &sess.Label, &sess.ClientKind, &sess.Origin); err != nil {
		return nil, err
	}
	return &sess, nil
}

// nullIfEmpty maps Go's "" (this codebase's usual empty-means-absent
// convention) to a genuine SQL NULL for workspace_id specifically, so
// FOREIGN KEY ... ON DELETE RESTRICT applies correctly (SQLite exempts
// NULL from FK checks) and an unscoped credential never blocks a
// workspace's deletion.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type rowScanner interface {
	Scan(dest ...any) error
}

// targetColumns is what scanTarget reads, in order.
const targetColumns = `id, name, kind, host, user, ssh_key_ref, workspace_root, permission_mode,
	purpose, allowed_agent_types, no_provision, no_shell, require_confirmation, relay, keep_idle_sessions, ssh_port, host_keys,
	ssh_proxy, created_at, updated_at, connection_changed_at, agent_args, personas`

func scanTarget(row rowScanner) (*registry.Target, error) {
	var t registry.Target
	var kind, allowed, agentArgs, personas string
	var connectionChanged sql.NullTime
	if err := row.Scan(&t.ID, &t.Name, &kind, &t.Host, &t.User, &t.SSHKeyRef, &t.WorkspaceRoot, &t.PermissionMode,
		&t.Policy.Purpose, &allowed, &t.Policy.NoProvision, &t.Policy.NoShell, &t.Policy.RequireConfirmation,
		&t.Policy.Relay, &t.Policy.KeepIdleSessions, &t.SSHPort, &t.HostKeys, &t.SSHProxy, &t.CreatedAt, &t.UpdatedAt,
		&connectionChanged, &agentArgs, &personas); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(agentArgs), &t.AgentArgs); err != nil {
		return nil, fmt.Errorf("unmarshal agent args: %w", err)
	}
	if len(t.AgentArgs) == 0 {
		t.AgentArgs = nil
	}
	if err := json.Unmarshal([]byte(personas), &t.Personas); err != nil {
		return nil, fmt.Errorf("unmarshal personas: %w", err)
	}
	if len(t.Personas) == 0 {
		t.Personas = nil
	}
	// NULL only on a row an older binary wrote after migration 35 ran (a
	// rollback): its last update is the best guess.
	t.ConnectionChangedAt = t.UpdatedAt
	if connectionChanged.Valid {
		t.ConnectionChangedAt = connectionChanged.Time
	}
	t.Kind = registry.TargetKind(kind)
	if err := json.Unmarshal([]byte(allowed), &t.Policy.AllowedAgentTypes); err != nil {
		return nil, fmt.Errorf("unmarshal allowed agent types: %w", err)
	}
	if len(t.Policy.AllowedAgentTypes) == 0 {
		t.Policy.AllowedAgentTypes = nil
	}
	return &t, nil
}

// marshalAgentArgs stores a target's pinned launch args (LOOM-307):
// JSON keyed by agent type, "{}" for none.
func marshalAgentArgs(args map[string]registry.AgentArgs) (string, error) {
	if args == nil {
		args = map[string]registry.AgentArgs{}
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("sqlite: marshal agent args: %w", err)
	}
	return string(b), nil
}

// marshalAllowedAgents stores a policy's agent-type list (LOOM-89).
func marshalAllowedAgents(agents []string) (string, error) {
	if agents == nil {
		agents = []string{}
	}
	b, err := json.Marshal(agents)
	if err != nil {
		return "", fmt.Errorf("sqlite: marshal allowed agent types: %w", err)
	}
	return string(b), nil
}

func requireRowAffected(res sql.Result, entity, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s %q", registry.ErrNotFound, entity, id)
	}
	return nil
}

// marshalPersonas stores a target's persona allow-lists (LOOM-350): JSON
// keyed by agent type, "{}" for none.
func marshalPersonas(personas map[string][]string) (string, error) {
	if personas == nil {
		personas = map[string][]string{}
	}
	b, err := json.Marshal(personas)
	if err != nil {
		return "", fmt.Errorf("sqlite: marshal personas: %w", err)
	}
	return string(b), nil
}
