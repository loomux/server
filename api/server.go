// Package api is Loomux's client-facing HTTP surface (design spec §9,
// §10 axis 1): a versioned /api/v1/... surface with real, login-gated
// Bearer-token auth in front of app.App.Dispatch — "there is no 'it's
// just me so no auth' shortcut" (spec §9), since clients are reachable
// outside the server process's own trust boundary. See README.md for
// the auth design and its deployment assumptions.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Loomux/server/dispatch"
	"github.com/Loomux/server/internal/health"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
	"github.com/Loomux/server/version"
)

// APIVersion is the server↔client API version this package serves
// (design spec §10 axis 1) — the "v1" in /api/v1/..., independent of
// version.Version (axis 4, the server's own release version).
const APIVersion = "v1"

// Dispatcher is what Server needs from the domain layer to run chat
// dispatches: the dispatch-job service (LOOM-80), satisfied by
// *dispatch.Service (app.App.Dispatches() in production). Every POST
// /dispatch becomes a job running on a server-owned context; the
// request only decides whether to wait for it.
type Dispatcher interface {
	Submit(ctx context.Context, req dispatch.Request) (*registry.Dispatch, error)
	// Wait blocks until the job is finished or ctx is done; ctx ending
	// never affects the job.
	Wait(ctx context.Context, id string) (*registry.Dispatch, error)
	Get(ctx context.Context, id string) (*registry.Dispatch, error)
	ListByConversation(ctx context.Context, conversationID string) ([]*registry.Dispatch, error)
	// Cancel stops a running job (LOOM-99): registry.ErrNotFound for an
	// unknown id, dispatch.ErrNotRunning for one that has ended.
	Cancel(ctx context.Context, id string) error
}

// TaskCanceller cancels a running task (LOOM-99): through the dispatch
// driving it if there is one, else directly. It returns the dispatch it
// cancelled, if any; registry.ErrNotFound for an unknown task and
// orchestrator.ErrTaskInactive for one that has ended. Satisfied by
// *app.App. Optional: with none configured (WithTaskCanceller), the
// endpoint answers 501.
type TaskCanceller interface {
	CancelTask(ctx context.Context, taskID string) (dispatchID string, err error)
}

// WorkspaceManager deletes and repairs workspaces (LOOM-70). Satisfied
// by *app.App. Optional: with none configured (WithWorkspaceManager),
// DELETE and PATCH /api/v1/workspaces/{id} answer 501.
type WorkspaceManager interface {
	// DeleteWorkspace deletes a workspace and its tasks and kills their
	// sessions, returning those it couldn't kill. registry.ErrNotFound for
	// an unknown id; a *registry.ConflictError says what blocks it.
	DeleteWorkspace(ctx context.Context, id string) ([]string, error)
	// DeleteWorkspaceAndWorktree is DeleteWorkspace that first removes
	// the workspace's git worktree from its target (LOOM-228); git's
	// refusal (changes not committed) is a *registry.ConflictError.
	DeleteWorkspaceAndWorktree(ctx context.Context, id string) ([]string, error)
	// SetWorkspaceStatus moves a workspace to idle (back in service) or
	// archived (out of it); errors as for DeleteWorkspace.
	SetWorkspaceStatus(ctx context.Context, id string, status registry.WorkspaceStatus) error
}

// SessionStore is the session-related slice of registry.Store this
// package needs — satisfied structurally by any registry.Store
// (including *app.App.Store()). ListSessions backs LOOM-47's
// session-listing/revoke-by-id endpoints; DeleteSession already served
// self-revoke-only (/logout) and is reused unchanged for revoke-by-id.
type SessionStore interface {
	CreateSession(ctx context.Context, s *registry.Session) error
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (*registry.Session, error)
	ListSessions(ctx context.Context) ([]*registry.Session, error)
	TouchSession(ctx context.Context, id string, lastUsedAt time.Time) error
	DeleteSession(ctx context.Context, id string) error
}

// WorkspaceLister is the workspace-listing slice of registry.Store this
// package needs — satisfied structurally by any registry.Store
// (including *app.App.Store()), mirroring SessionStore's narrow-seam
// pattern.
type WorkspaceLister interface {
	ListWorkspaces(ctx context.Context) ([]*registry.Workspace, error)
	// GetWorkspace backs GET /api/v1/workspaces/{id} (LOOM-215);
	// registry.ErrNotFound for an unknown id.
	GetWorkspace(ctx context.Context, id string) (*registry.Workspace, error)
}

// TaskLister is the unfiltered task-listing slice of registry.Store this
// package needs to serve conversation listing/history (LOOM-18) —
// satisfied structurally by any registry.Store. Unfiltered because a
// conversation isn't pinned to one workspace: the router can route the
// same conversation_id to a different workspace on a later message, so
// grouping/filtering by conversation has to happen above
// ListTasksByWorkspace's per-workspace scope.
type TaskLister interface {
	ListTasks(ctx context.Context) ([]*registry.Task, error)
}

// streamQueries are the narrow reads a conversation's event stream polls
// with (LOOM-145): one conversation's tasks, and only messages and jobs
// that are new since the last poll. Every registry.Store has them; a
// store without them gets the full reads the stream used before.
type streamQueries interface {
	ListTasksByConversation(ctx context.Context, conversationID string) ([]*registry.Task, error)
	ListMessagesAfter(ctx context.Context, conversationID, afterID string) ([]*registry.Message, error)
	ListDispatchesAfter(ctx context.Context, conversationID, afterID string, also []string) ([]*registry.Dispatch, error)
}

// MessageLister is the message-transcript slice of registry.Store this
// package needs to extend conversation-detail (LOOM-18) with real chat
// turns instead of only task-lifecycle rows (LOOM-31), and to list
// conversations that never touched a task (LOOM-62) — satisfied
// structurally by any registry.Store, mirroring TaskLister.
type MessageLister interface {
	ListMessagesByConversation(ctx context.Context, conversationID string) ([]*registry.Message, error)
	ListConversationActivity(ctx context.Context) ([]*registry.ConversationActivity, error)
	ListConfirmationsByConversation(ctx context.Context, conversationID string) ([]*registry.Confirmation, error)
}

// AttachInfoStore is the get-chain slice of registry.Store LOOM-20's
// attach-info endpoint needs to resolve a task down to the target a
// human would SSH into: task -> its workspace -> that workspace's
// target. Satisfied structurally by any registry.Store, mirroring this
// package's other narrow seams.
type AttachInfoStore interface {
	GetTask(ctx context.Context, id string) (*registry.Task, error)
	GetWorkspace(ctx context.Context, id string) (*registry.Workspace, error)
	GetTarget(ctx context.Context, id string) (*registry.Target, error)
}

// TargetStore is the target-CRUD slice of registry.Store behind the
// /api/v1/targets endpoints (LOOM-59). Those store methods existed and
// were tested from the start but had no production caller at all, which
// left registering a target possible only by hand-writing a row into
// sqlite on the deployment host — and so left a fresh deployment with
// nowhere to dispatch work. Satisfied structurally by any
// registry.Store, mirroring this package's other narrow seams.
type TargetStore interface {
	CreateTarget(ctx context.Context, t *registry.Target) error
	GetTarget(ctx context.Context, id string) (*registry.Target, error)
	ListTargets(ctx context.Context) ([]*registry.Target, error)
	UpdateTarget(ctx context.Context, t *registry.Target) error
	DeleteTarget(ctx context.Context, id string) error
	// ListTargetAgents backs GET /targets/{id}/agents (LOOM-71): the
	// recorded agent CLI availability on a target.
	ListTargetAgents(ctx context.Context, targetID string) ([]*registry.TargetAgent, error)
	// ListTargetHealth backs each target's health in GET /targets
	// (LOOM-86); a target never probed has no entry.
	ListTargetHealth(ctx context.Context) ([]*registry.TargetHealth, error)
}

// TargetProber probes a target's health and agent CLIs now and records
// the results (LOOM-86) — satisfied by *app.App. Optional: with none
// configured (WithTargetProber), the probe endpoint answers 501.
type TargetProber interface {
	ProbeTarget(ctx context.Context, targetID string) (*registry.TargetHealth, []*registry.TargetAgent, error)
}

// TaskTurnStore is what GET /tasks/{id}/transcript reads (LOOM-91) —
// satisfied by any registry.Store.
type TaskTurnStore interface {
	GetTask(ctx context.Context, id string) (*registry.Task, error)
	ListTaskTurnsPage(ctx context.Context, taskID, beforeID string, limit int) ([]*registry.TaskTurn, bool, error)
}

// HealthChecker is the narrow seam the health endpoints need from the
// domain layer (LOOM-105). It is satisfied by *health.Checker.
type HealthChecker interface {
	Shallow(ctx context.Context) health.Result
	Deep(ctx context.Context) health.Result
}

// defaultSessionTTL is the sliding-expiration window: a session stays
// valid as long as it's used at least once within this window: 30 days,
// reasonable for a personal single-user tool used from mobile.
const defaultSessionTTL = 30 * 24 * time.Hour

// defaultSessionMaxAge is a session's absolute lifetime (LOOM-175): past
// it the session ends however recently it was used, so a token that
// leaked once doesn't stay good for as long as someone keeps using it.
// 90 days: three sliding windows, so a device used daily signs in again
// about once a quarter.
const defaultSessionMaxAge = 90 * 24 * time.Hour

// defaultLoginBackoffBase/Max are loginThrottle's production timing: a
// mistyped password barely registers (1s), while a sustained brute-force
// attempt tops out waiting 30s between guesses — see throttle.go for why
// this is backoff, not a hard lockout.
const (
	defaultLoginBackoffBase = time.Second
	defaultLoginBackoffMax  = 30 * time.Second
)

// defaultStreamPollInterval is how often the conversation-stream endpoint
// (LOOM-21) re-checks task state for changes worth pushing to a
// connected client — frequent enough to feel live, infrequent enough not
// to hammer sqlite for what's still a polling loop under the hood.
const defaultStreamPollInterval = 500 * time.Millisecond

// streamHeartbeatInterval is how often a connected stream gets an SSE
// comment line, purely to keep the connection alive through the
// reverse-proxy deployment model this API assumes (README) — proxies
// commonly time out an idle-looking connection well before any real
// status change would otherwise be sent.
const streamHeartbeatInterval = 15 * time.Second

// Server is the client-facing HTTP API. It implements http.Handler —
// callers decide how to actually listen (http.ListenAndServe,
// httptest.Server, etc.), keeping this package transport-agnostic about
// TLS/networking (deployment assumption: plain HTTP behind a reverse
// proxy that terminates TLS — see README.md).
type Server struct {
	dispatcher Dispatcher
	sessions   SessionStore
	workspaces WorkspaceLister
	// workspaceProvisioner backs POST /api/v1/workspaces (LOOM-215); nil
	// answers 501.
	workspaceProvisioner WorkspaceProvisioner
	tasks                TaskLister
	messages             MessageLister
	streamQ              streamQueries
	attachInfo           AttachInfoStore
	targets              TargetStore
	targetProber         TargetProber
	agentSignIns         AgentSignIns
	taskTurns            TaskTurnStore
	events               EventStore
	userWaits            WaitStore
	scanHostKey          HostKeyScanner
	hostKeys             HostKeyStore
	scans                *scanResults
	workspaceManager     WorkspaceManager
	taskCanceller        TaskCanceller
	taskHolds            TaskHolds
	credentials          CredentialStore
	sshKeys              SSHKeyStore
	routerSettings       RouterSettings
	plugins              Plugins
	machines             Machines
	dropSSHKey           func(id string)
	resolveSSHConfig     SSHConfigResolver
	// migrating is held while a migrate-ssh is applied (LOOM-138).
	migrating          sync.Mutex
	agentTypes         []string
	agentArgsCheck     AgentArgsCheck
	personaCheck       PersonaCheck
	personaAgentCheck  PersonaAgentCheck
	health             HealthChecker
	passwordHash       []byte
	sessionTTL         time.Duration
	sessionMaxAge      time.Duration
	loginThrottle      *loginThrottle
	localTargets       bool
	loginDevices       *loginDevices
	streams            sessionStreams
	streamPollInterval time.Duration
	streamHeartbeat    time.Duration
	staticDir          string
	web                WebBundles
	static             http.HandlerFunc
	mux                *http.ServeMux
	// waits are blocking dispatches' waits (LOOM-182): ended with their
	// session like streams, but not by EndStreams at shutdown, which
	// leaves them to the HTTP drain as before.
	waits sessionStreams
	// now is the clock sessions are stamped and expired by: time.Now,
	// or a test's fake one (LOOM-200).
	now func() time.Time
	// tmuxSocket is the instance's tmux socket attach-info names
	// (LOOM-202); "" is targets.DefaultTmuxSocket. See WithTmuxSocket.
	tmuxSocket string
}

// Option configures a Server constructed via NewServer.
type Option func(*Server)

// WithSessionTTL overrides the default sliding-expiration window.
func WithSessionTTL(d time.Duration) Option {
	return func(s *Server) { s.sessionTTL = d }
}

// WithSessionMaxAge overrides a session's absolute lifetime
// (defaultSessionMaxAge); 0 means none, only the sliding window.
func WithSessionMaxAge(d time.Duration) Option {
	return func(s *Server) { s.sessionMaxAge = d }
}

// sessionExpired reports whether sess is past its sliding window or its
// absolute lifetime at now: requireAuth's test, which the session list
// and an open stream's re-check share.
func (s *Server) sessionExpired(sess *registry.Session, now time.Time) bool {
	if now.Sub(sess.LastUsedAt) > s.sessionTTL {
		return true
	}
	return s.sessionMaxAge > 0 && now.Sub(sess.CreatedAt) > s.sessionMaxAge
}

// WithLoginBackoff overrides /login's default exponential-backoff timing
// (base delay after the first failure, capped at max). Mainly for tests;
// production defaults are defaultLoginBackoffBase/Max.
func WithLoginBackoff(base, max time.Duration) Option {
	return func(s *Server) { s.loginThrottle = newLoginThrottle(base, max) }
}

// WithStreamPollInterval overrides the conversation-stream endpoint's
// default polling interval (see defaultStreamPollInterval). Mainly for
// tests, so they don't wait a full production-length interval per event.
func WithStreamPollInterval(d time.Duration) Option {
	return func(s *Server) { s.streamPollInterval = d }
}

// WithLocalTargets says whether targets of kind "local" may be
// registered (LOOM-141; app.Config.LocalTargetsOff). On by default.
func WithLocalTargets(on bool) Option {
	return func(s *Server) { s.localTargets = on }
}

// WithTmuxSocket names the instance's tmux socket (its executors'
// ExecutorOptions.TmuxSocket) in attach-info (LOOM-202). Without it,
// targets.DefaultTmuxSocket.
func WithTmuxSocket(name string) Option {
	return func(s *Server) { s.tmuxSocket = name }
}

// tmuxSocketName is the socket attach-info names.
func (s *Server) tmuxSocketName() string {
	if s.tmuxSocket == "" {
		return targets.DefaultTmuxSocket
	}
	return s.tmuxSocket
}

// WithStreamHeartbeat overrides the stream's heartbeat interval, which is
// also how often an open stream re-checks its session. For tests.
func WithStreamHeartbeat(d time.Duration) Option {
	return func(s *Server) { s.streamHeartbeat = d }
}

// WithStaticDir configures Server to serve a built single-page-app from
// dir for any request whose path does not start with /api/ — the web
// client's Vite build output (design spec docs/design/web-client-design.md,
// "Hosting / serving integration"; GitHub issue LOOM-33). A request that
// resolves to a real file under dir is served as-is (correct Content-Type
// via http.FileServer); anything else — an unknown path, or a client-side
// route like /conversations/abc123 that only exists in the SPA's own
// router — falls back to dir/index.html, so a hard refresh on a deep link
// gets the SPA shell instead of a 404. Unset (the default): every such
// request still 404s, unchanged from before this option existed.
func WithStaticDir(dir string) Option {
	return func(s *Server) { s.staticDir = dir }
}

// WithAgentSignIns enables POST and DELETE
// /api/v1/targets/{id}/agents/{agent_type}/sign-in (LOOM-316).
func WithAgentSignIns(a AgentSignIns) Option {
	return func(s *Server) { s.agentSignIns = a }
}

// WithTargetProber enables POST /api/v1/targets/{id}/probe (LOOM-86).
func WithTargetProber(p TargetProber) Option {
	return func(s *Server) { s.targetProber = p }
}

// WithWorkspaceManager enables DELETE and PATCH /api/v1/workspaces/{id}
// (LOOM-70).
func WithWorkspaceManager(m WorkspaceManager) Option {
	return func(s *Server) { s.workspaceManager = m }
}

// WithTaskCanceller enables POST /api/v1/tasks/{id}/cancel (LOOM-99).
func WithTaskCanceller(c TaskCanceller) Option {
	return func(s *Server) { s.taskCanceller = c }
}

// WithAgentTypes names the agent types this server can launch, so a
// target's allowed_agent_types can be checked against them (LOOM-122).
// Without it any non-blank name is accepted.
func WithAgentTypes(names []string) Option {
	return func(s *Server) { s.agentTypes = append([]string(nil), names...) }
}

// WithTaskTurns enables GET /api/v1/tasks/{id}/transcript (LOOM-91).
func WithTaskTurns(t TaskTurnStore) Option {
	return func(s *Server) { s.taskTurns = t }
}

// WithHealthChecker sets the checker used by /api/v1/health and
// /api/v1/health/deep (LOOM-105). A nil value is accepted and ignored.
func WithHealthChecker(h HealthChecker) Option {
	return func(s *Server) { s.health = h }
}

// NewServer constructs a Server. passwordHash is a bcrypt hash (see
// HashPassword) — the single v1 user's credential, verified at login;
// never a plaintext password.
func NewServer(dispatcher Dispatcher, sessions SessionStore, workspaces WorkspaceLister, tasks TaskLister, messages MessageLister, attachInfo AttachInfoStore, targets TargetStore, passwordHash []byte, opts ...Option) *Server {
	s := &Server{
		dispatcher:         dispatcher,
		sessions:           sessions,
		workspaces:         workspaces,
		tasks:              tasks,
		messages:           messages,
		attachInfo:         attachInfo,
		targets:            targets,
		passwordHash:       passwordHash,
		sessionTTL:         defaultSessionTTL,
		sessionMaxAge:      defaultSessionMaxAge,
		now:                time.Now,
		loginThrottle:      newLoginThrottle(defaultLoginBackoffBase, defaultLoginBackoffMax),
		streamPollInterval: defaultStreamPollInterval,
		localTargets:       true,
		streamHeartbeat:    streamHeartbeatInterval,
	}
	for _, opt := range opts {
		opt(s)
	}
	// Asserted on the MessageLister (in production, the store): a
	// wrapper that hides these methods quietly brings back full reads.
	s.streamQ, _ = messages.(streamQueries)
	s.loginDevices = newLoginDevices(passwordHash, s.loginThrottle.base, s.loginThrottle.max)
	switch {
	case s.web != nil:
		s.static = newStaticHandler(s.web.Root)
	case s.staticDir != "":
		dir := s.staticDir
		s.static = newStaticHandler(func() string { return dir })
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/logout", s.requireAuth(s.handleLogout))
	mux.HandleFunc("GET /api/v1/sessions", s.requireAuth(s.handleListSessions))
	mux.HandleFunc("POST /api/v1/sessions", s.requireAuth(s.handleLinkSession))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.requireAuth(s.handleRevokeSession))
	mux.HandleFunc("POST /api/v1/dispatch", s.requireAuth(s.handleDispatch))
	mux.HandleFunc("GET /api/v1/dispatches/{id}", s.requireAuth(s.handleGetDispatch))
	mux.HandleFunc("POST /api/v1/dispatches/{id}/cancel", s.requireAuth(s.handleCancelDispatch))
	mux.HandleFunc("GET /api/v1/workspaces", s.requireAuth(s.handleListWorkspaces))
	mux.HandleFunc("POST /api/v1/workspaces", s.requireAuth(s.handleCreateWorkspace))
	mux.HandleFunc("GET /api/v1/workspaces/{id}", s.requireAuth(s.handleGetWorkspace))
	mux.HandleFunc("DELETE /api/v1/workspaces/{id}", s.requireAuth(s.handleDeleteWorkspace))
	mux.HandleFunc("PATCH /api/v1/workspaces/{id}", s.requireAuth(s.handlePatchWorkspace))
	mux.HandleFunc("GET /api/v1/conversations", s.requireAuth(s.handleListConversations))
	mux.HandleFunc("GET /api/v1/stream", s.requireAuth(s.handleListStream))
	mux.HandleFunc("GET /api/v1/waits", s.requireAuth(s.handleListWaits))
	mux.HandleFunc("GET /api/v1/conversations/{id}", s.requireAuth(s.handleGetConversation))
	mux.HandleFunc("GET /api/v1/conversations/{id}/stream", s.requireAuth(s.handleStream))
	mux.HandleFunc("GET /api/v1/conversations/{id}/events", s.requireAuth(s.handleConversationEvents))
	mux.HandleFunc("GET /api/v1/tasks/{id}/attach-info", s.requireAuth(s.handleAttachInfo))
	mux.HandleFunc("GET /api/v1/tasks/{id}/transcript", s.requireAuth(s.handleTaskTranscript))
	mux.HandleFunc("POST /api/v1/tasks/{id}/cancel", s.requireAuth(s.handleCancelTask))
	mux.HandleFunc("POST /api/v1/tasks/{id}/takeover", s.requireAuth(s.handleTakeover))
	mux.HandleFunc("POST /api/v1/tasks/{id}/takeover/heartbeat", s.requireAuth(s.handleHoldHeartbeat))
	mux.HandleFunc("POST /api/v1/tasks/{id}/release", s.requireAuth(s.handleRelease))
	mux.HandleFunc("POST /api/v1/targets", s.requireAuth(s.handleCreateTarget))
	mux.HandleFunc("GET /api/v1/targets", s.requireAuth(s.handleListTargets))
	mux.HandleFunc("GET /api/v1/targets/{id}", s.requireAuth(s.handleGetTarget))
	mux.HandleFunc("POST /api/v1/targets/{id}/start", s.requireAuth(s.handleStartTarget))
	mux.HandleFunc("POST /api/v1/targets/{id}/stop", s.requireAuth(s.handleStopTarget))
	mux.HandleFunc("POST /api/v1/targets/{id}/recreate", s.requireAuth(s.handleRecreateTarget))
	mux.HandleFunc("PUT /api/v1/targets/{id}", s.requireAuth(s.handleUpdateTarget))
	mux.HandleFunc("DELETE /api/v1/targets/{id}", s.requireAuth(s.handleDeleteTarget))
	mux.HandleFunc("GET /api/v1/targets/{id}/agents", s.requireAuth(s.handleListTargetAgents))
	mux.HandleFunc("POST /api/v1/targets/{id}/probe", s.requireAuth(s.handleProbeTarget))
	mux.HandleFunc("POST /api/v1/targets/{id}/agents/{agent_type}/sign-in", s.requireAuth(s.handleAgentSignIn))
	mux.HandleFunc("DELETE /api/v1/targets/{id}/agents/{agent_type}/sign-in", s.requireAuth(s.handleCloseAgentSignIn))
	mux.HandleFunc("POST /api/v1/targets/{id}/test", s.requireAuth(s.handleTestTarget))
	mux.HandleFunc("POST /api/v1/targets/{id}/scan-host-key", s.requireAuth(s.handleScanHostKey))
	mux.HandleFunc("POST /api/v1/targets/{id}/pin", s.requireAuth(s.handlePinHostKey))
	mux.HandleFunc("DELETE /api/v1/targets/{id}/pin", s.requireAuth(s.handleUnpinHostKey))
	mux.HandleFunc("POST /api/v1/targets/{id}/migrate-ssh", s.requireAuth(s.handleMigrateSSH))
	mux.HandleFunc("GET /api/v1/credentials", s.requireAuth(s.handleListCredentials))
	mux.HandleFunc("POST /api/v1/credentials", s.requireAuth(s.handleCreateCredential))
	mux.HandleFunc("PUT /api/v1/credentials/{id}/value", s.requireAuth(s.handleSetCredentialValue))
	mux.HandleFunc("DELETE /api/v1/credentials/{id}", s.requireAuth(s.handleDeleteCredential))
	mux.HandleFunc("GET /api/v1/ssh-keys", s.requireAuth(s.handleListSSHKeys))
	mux.HandleFunc("POST /api/v1/ssh-keys", s.requireAuth(s.handleCreateSSHKey))
	mux.HandleFunc("DELETE /api/v1/ssh-keys/{id}", s.requireAuth(s.handleDeleteSSHKey))
	mux.HandleFunc("GET /api/v1/plugins/available", s.requireAuth(s.handleListAvailablePlugins))
	mux.HandleFunc("GET /api/v1/plugins", s.requireAuth(s.handleListPlugins))
	mux.HandleFunc("POST /api/v1/plugins", s.requireAuth(s.handleInstallPlugin))
	mux.HandleFunc("GET /api/v1/plugins/{id}", s.requireAuth(s.handleGetPlugin))
	mux.HandleFunc("GET /api/v1/plugins/{id}/targets", s.requireAuth(s.handleDescribePluginTargets))
	mux.HandleFunc("PUT /api/v1/plugins/{id}/config", s.requireAuth(s.handleSetPluginConfig))
	mux.HandleFunc("POST /api/v1/plugins/{id}/enable", s.requireAuth(s.handleEnablePlugin))
	mux.HandleFunc("POST /api/v1/plugins/{id}/disable", s.requireAuth(s.handleDisablePlugin))
	mux.HandleFunc("POST /api/v1/plugins/{id}/upgrade", s.requireAuth(s.handleUpgradePlugin))
	mux.HandleFunc("POST /api/v1/plugins/{id}/check", s.requireAuth(s.handleCheckPlugin))
	mux.HandleFunc("DELETE /api/v1/plugins/{id}", s.requireAuth(s.handleUninstallPlugin))
	mux.HandleFunc("GET /api/v1/settings/router", s.requireAuth(s.handleGetRouterSettings))
	mux.HandleFunc("GET /api/v1/settings/router/audit", s.requireAuth(s.handleListRouterSettingsChanges))
	mux.HandleFunc("PUT /api/v1/settings/router/{tier}", s.requireAuth(s.handleSetRouterTier))
	mux.HandleFunc("DELETE /api/v1/settings/router/{tier}", s.requireAuth(s.handleClearRouterTier))
	mux.HandleFunc("POST /api/v1/settings/router/{tier}/test", s.requireAuth(s.handleTestRouterTier))
	mux.HandleFunc("POST /api/v1/settings/router/{tier}/models", s.requireAuth(s.handleListRouterModels))
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/health/deep", s.requireAuth(s.handleHealthDeep))
	mux.HandleFunc("GET /api/v1/version", s.handleVersion)
	mux.HandleFunc("GET /api/v1/web/version", s.requireAuth(s.handleWebVersion))
	mux.HandleFunc("POST /api/v1/web/update", s.requireAuth(s.handleWebUpdate))
	mux.HandleFunc("POST /api/v1/web/rollback", s.requireAuth(s.handleWebRollback))
	s.mux = mux
	return s
}

// ServeHTTP implements http.Handler. Any /api/... path outside /api/v1/
// (a different or unsupported version, or the bare /api/ root) is
// rejected here, before reaching the mux — design spec §10 axis 1: "a
// mismatch is a clear rejection ... not silent breakage," structured
// rather than a bare 404. This check is a simple path-prefix test done
// ahead of routing, not a registered ServeMux pattern, specifically so
// it can never shadow a real /api/v1/... route hit with the wrong HTTP
// method (ServeMux's own 405 for that case is the correct, distinct
// response — a known path used incorrectly, not an unknown version).
//
// Every other path (anything not equal to /api and not starting with
// /api/) goes to the static handler when WithStaticDir was used
// (LOOM-33) — never to mux, so a static build can never shadow or be
// shadowed by an /api/v1/ route. Without WithStaticDir, those paths 404
// via http.NotFound, matching this package's behavior before this option
// existed. The bare "/api" case (no trailing slash) is checked
// explicitly alongside the "/api/" prefix — strings.HasPrefix alone
// would miss it, letting an API-shaped path fall through to the static
// handler and get served the SPA shell instead of the same
// unsupported-path rejection "/api/v2/..." already gets.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setCommonHeaders(w, r)
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Security-Policy", apiCSP)
		w.Header().Set("Cache-Control", "no-store")
		if !strings.HasPrefix(r.URL.Path, "/api/v1/") {
			s.handleUnsupportedAPIPath(w, r)
			return
		}
		if h, pattern := s.mux.Handler(r); pattern == "" {
			s.handleNoRoute(w, r, h)
			return
		}
		s.mux.ServeHTTP(w, r)
		return
	}
	if s.static != nil {
		s.static(w, r)
		return
	}
	http.NotFound(w, r)
}

type loginRequest struct {
	Password string `json:"password"`
	// Device (LOOM-151) is optional: the device token an earlier login
	// on this browser returned. A known one is throttled on its own
	// backoff, not the global one strangers' failures drive.
	Device string `json:"device,omitempty"`
}

type loginResponse struct {
	Token string `json:"token"`
	// Device is this browser's device token, to send with its next
	// login: the one it presented if still valid, else a new one.
	Device string `json:"device"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if !readJSON(w, r, &req) {
		return
	}
	throttle := s.loginThrottle
	device := req.Device
	if th := s.loginDevices.throttle(device); th != nil {
		throttle = th
	} else {
		device = ""
	}

	// admit, not a bare wait check: it reserves the check, so attempts
	// sent together are checked one at a time, each after its backoff.
	if wait := throttle.admit(); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "too many failed login attempts, try again later")
		return
	}
	verdict := false
	defer func() {
		if !verdict { // a panic mid-check must not hold the throttle
			throttle.release()
		}
	}()
	if err := checkPassword(s.passwordHash, req.Password); err != nil {
		verdict = true
		throttle.recordFailure()
		writeError(w, http.StatusUnauthorized, "invalid password")
		return
	}
	verdict = true
	throttle.recordSuccess()

	token, tokenHash, err := newToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	// A login is the web's (its only caller, LOOM-268), and the only
	// kind of session that may approve a link.
	now := s.now().UTC()
	sess := &registry.Session{ID: uuid.NewString(), TokenHash: tokenHash, CreatedAt: now, LastUsedAt: now,
		ClientKind: registry.SessionKindWeb, Origin: registry.SessionOriginLogin}
	if err := s.sessions.CreateSession(r.Context(), sess); err != nil {
		writeError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	if device == "" {
		if device, err = s.loginDevices.issue(); err != nil {
			writeError(w, http.StatusInternalServerError, "could not create session")
			return
		}
	}

	writeJSON(w, http.StatusOK, loginResponse{Token: token, Device: device})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := sessionFromContext(r.Context())
	if err := s.sessions.DeleteSession(r.Context(), sess.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not revoke session")
		return
	}
	s.streams.end(sess.ID)
	s.waits.end(sess.ID)
	s.endSessionHolds(r.Context(), sess.ID)
	w.WriteHeader(http.StatusNoContent)
}

type sessionSummary struct {
	ID         string    `json:"id"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	// Label names the session's device ("laptop") and ClientKind its
	// client (web, tui, app, or empty when unknown), so the right row
	// can be revoked (LOOM-268). Either may be empty.
	Label      string `json:"label"`
	ClientKind string `json:"client_kind"`
	// Current marks the session backing this very request's Bearer
	// token, so a "your devices" UI can label one row "this device"
	// without ever seeing a token or token hash — this API never
	// returns either (see Session.TokenHash's own doc comment on why).
	Current bool `json:"current"`
}

type listSessionsResponse struct {
	Sessions []sessionSummary `json:"sessions"`
}

// handleListSessions serves GET /api/v1/sessions (LOOM-47): every
// active session — every device/client currently holding a valid Bearer
// token — most-recently-used first (SessionStore.ListSessions's own
// order), so a client can render a "log out other devices" view. Never
// exposes TokenHash; there is no way to turn a listed session back into
// a usable credential.
//
// "Active" is enforced here explicitly: expiration is a sliding TTL
// (sessionTTL) that requireAuth otherwise only checks opportunistically
// — against whichever single token a request happens to present, with
// stale rows left in the store untouched until that token is next used
// (see requireAuth's own doc comment). Left unfiltered, a session past
// its TTL would still show up here as if it were live, even though the
// same token would already be rejected by requireAuth. This applies the
// identical time.Since(LastUsedAt) > sessionTTL check so the listing's
// definition of "active" actually matches requireAuth's.
func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.sessions.ListSessions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list sessions")
		return
	}
	current := sessionFromContext(r.Context())
	now := s.now()

	out := make([]sessionSummary, 0, len(sessions))
	for _, sess := range sessions {
		if s.sessionExpired(sess, now) {
			continue
		}
		out = append(out, newSessionSummary(sess, current))
	}
	writeJSON(w, http.StatusOK, listSessionsResponse{Sessions: out})
}

// handleRevokeSession serves DELETE /api/v1/sessions/{id} (LOOM-47):
// revoke any session by id, immediately invalidating whatever Bearer
// token it backs — the same underlying operation /logout already
// performs for the presented token, generalized to any id a client
// learned from GET /api/v1/sessions (e.g. "sign out that other
// device"). Revoking the session backing the current request is
// allowed and behaves exactly like /logout; there's no special case for
// it. 404 if id doesn't name an existing session (SessionStore.
// DeleteSession's own registry.ErrNotFound, e.g. it was already revoked
// or never existed).
func (s *Server) handleRevokeSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.sessions.DeleteSession(r.Context(), id); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no such session")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not revoke session")
		return
	}
	s.streams.end(id)
	s.waits.end(id)
	s.endSessionHolds(r.Context(), id)
	w.WriteHeader(http.StatusNoContent)
}

type workspaceSummary struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	TargetID       string     `json:"target_id"`
	Status         string     `json:"status"`
	Tags           []string   `json:"tags"`
	Description    string     `json:"description"`
	RollingSummary string     `json:"rolling_summary"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	// StatusReason says why the workspace is in its status, e.g. what
	// made it failed (LOOM-77). Omitted when there's nothing to say.
	StatusReason string `json:"status_reason,omitempty"`
}

type listWorkspacesResponse struct {
	Workspaces []workspaceSummary `json:"workspaces"`
}

// handleListWorkspaces returns a summary of every registered workspace
// (id/name/target/status plus tags/description/rolling_summary/
// last_used_at), sorted by name (registry.Store's own
// ListWorkspaces order). Wraps WorkspaceLister.ListWorkspaces.
func (s *Server) handleListWorkspaces(w http.ResponseWriter, r *http.Request) {
	workspaces, err := s.workspaces.ListWorkspaces(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list workspaces")
		return
	}
	out := make([]workspaceSummary, 0, len(workspaces))
	for _, ws := range workspaces {
		out = append(out, newWorkspaceSummary(ws))
	}
	writeJSON(w, http.StatusOK, listWorkspacesResponse{Workspaces: out})
}

type deleteWorkspaceResponse struct {
	// SessionsNotKilled are tmux sessions of the deleted tasks that
	// couldn't be killed (the target unreachable, say); the orphan sweep
	// removes them later.
	SessionsNotKilled []string `json:"sessions_not_killed"`
}

// handleDeleteWorkspace deletes a workspace, its tasks and their tmux
// sessions (LOOM-70). The chat transcript stays; the workspace's files
// on the target are not touched. 409 says what blocks the delete.
func (s *Server) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	if s.workspaceManager == nil {
		writeError(w, http.StatusNotImplemented, "workspace management is not configured on this server")
		return
	}
	del := s.workspaceManager.DeleteWorkspace
	switch r.URL.Query().Get("remove_worktree") {
	case "", "false":
	case "true":
		// A git_worktree workspace's worktree goes too (LOOM-228); its
		// branch stays.
		del = s.workspaceManager.DeleteWorkspaceAndWorktree
	default:
		writeError(w, http.StatusBadRequest, "remove_worktree must be true or false")
		return
	}
	left, err := del(r.Context(), r.PathValue("id"))
	if err != nil {
		writeWorkspaceManageError(w, err, "could not delete workspace")
		return
	}
	writeJSON(w, http.StatusOK, deleteWorkspaceResponse{SessionsNotKilled: orEmpty(left)})
}

type patchWorkspaceRequest struct {
	Status string `json:"status"`
}

// handlePatchWorkspace sets a workspace's status (LOOM-70): "idle" puts a
// failed or archived one back in service once its directory is confirmed
// on the target, "archived" takes one out. Nothing else is settable.
func (s *Server) handlePatchWorkspace(w http.ResponseWriter, r *http.Request) {
	if s.workspaceManager == nil {
		writeError(w, http.StatusNotImplemented, "workspace management is not configured on this server")
		return
	}
	var req patchWorkspaceRequest
	if !readJSON(w, r, &req) {
		return
	}
	status := registry.WorkspaceStatus(req.Status)
	if status != registry.WorkspaceStatusIdle && status != registry.WorkspaceStatusArchived {
		writeError(w, http.StatusBadRequest, `status must be "idle" or "archived"`)
		return
	}
	if err := s.workspaceManager.SetWorkspaceStatus(r.Context(), r.PathValue("id"), status); err != nil {
		writeWorkspaceManageError(w, err, "could not update workspace")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeWorkspaceManageError(w http.ResponseWriter, err error, fallback string) {
	var conflict *registry.ConflictError
	switch {
	case errors.Is(err, registry.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such workspace")
	case errors.As(err, &conflict):
		writeError(w, http.StatusConflict, conflict.Reason)
	default:
		writeError(w, http.StatusInternalServerError, fallback)
	}
}

// orEmpty returns s when non-nil, otherwise an empty (non-nil) slice. It
// keeps JSON serialization of []string fields as [] instead of null.
func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

type conversationSummary struct {
	ConversationID string    `json:"conversation_id"`
	WorkspaceID    string    `json:"workspace_id"`
	Status         string    `json:"status"`
	UpdatedAt      time.Time `json:"updated_at"`
	// Preview (LOOM-45) is the conversation's first-ever message,
	// truncated to previewMaxRunes — a short snippet for a conversation
	// list UI row, matching how most chat clients label a thread by its
	// opening line rather than its most recent one (which is already
	// visible as Status/UpdatedAt). Empty only for a conversation with
	// tasks but no logged message yet (a turn is logged — see logTurn —
	// once its reply exists, so a first turn still in flight has none).
	Preview string `json:"preview"`
	// HeldBy is who drives the conversation's task from a terminal, and
	// since when; absent when nobody does (LOOM-267).
	HeldBy *heldBy `json:"held_by,omitempty"`
	// Watchers is how many watch holds the conversation's tasks have:
	// sessions attached read-only, beside whoever drives. Absent when
	// nobody watches (LOOM-271).
	Watchers int `json:"watchers,omitempty"`
	// PendingConfirmationID is the offer the conversation waits on a yes
	// or no for: its newest one still pending and not past its deadline,
	// answered by POST /dispatch with confirmation_id. Absent when there
	// is none (LOOM-267).
	PendingConfirmationID string `json:"pending_confirmation_id,omitempty"`
	// WaitingSince is when the wait Status is about began, for a row
	// whose latest task is stopped at a prompt or awaits a reply:
	// earlier than UpdatedAt if one prompt replaced another. Absent for
	// any other (LOOM-322).
	WaitingSince *time.Time `json:"waiting_since,omitempty"`
}

// heldBy is a list row's holder: the hold's client and when it was
// taken.
type heldBy struct {
	ClientKind  string    `json:"client_kind"`
	ClientLabel string    `json:"client_label"`
	Since       time.Time `json:"since"`
}

type listConversationsResponse struct {
	Conversations []conversationSummary `json:"conversations"`
	// HasMore says conversations beyond this response remain: only ever
	// true when ?limit= cut the list short. Lists that can grow carry it
	// so paging can arrive without breaking a client (api/README.md,
	// "Lists and paging").
	HasMore bool `json:"has_more"`
}

// maxListPage bounds ?limit= on the conversation list and on a
// conversation's messages. Neither has a default limit: without one,
// the whole list comes back, as before has_more existed.
const maxListPage = 500

// parseListLimit reads an optional ?limit= value: 0 when absent (no
// limit), an error message when it isn't a number from 1 to maxListPage.
func parseListLimit(raw string) (int, string) {
	if raw == "" {
		return 0, ""
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxListPage {
		return 0, fmt.Sprintf("limit must be a number from 1 to %d", maxListPage)
	}
	return n, ""
}

// previewMaxRunes bounds conversationSummary.Preview's length. 200 is
// generous enough to show a real opening sentence or two in a list row,
// short enough that one long first message can't bloat the whole
// listing response.
const previewMaxRunes = 200

// firstMessagePreview truncates a conversation's first message to
// previewMaxRunes runes (not bytes, so multi-byte UTF-8 text isn't cut
// mid-rune), appending "…" when truncated.
func firstMessagePreview(content string) string {
	runes := []rune(content)
	if len(runes) <= previewMaxRunes {
		return content
	}
	return string(runes[:previewMaxRunes]) + "…"
}

// handleListConversations returns one summary row per distinct
// conversation_id, sorted most-recently-updated first — the "which
// conversation is active" overview. A conversation isn't a stored entity
// (design spec has no such table), so it is assembled from both places
// one leaves a trace:
//
//   - tasks: the conversation's most-recently-updated task supplies
//     WorkspaceID and Status, since the same conversation can span more
//     than one task (LOOM-13 continuation, or a later message routed to a
//     different workspace by the router).
//   - the message log: every logged turn, including answer_directly turns
//     that create no task at all. A conversation made only of those
//     (LOOM-62) has no task to describe it, so it is listed with no
//     WorkspaceID and Status "completed" — every turn already has its
//     reply; nothing is running or waiting on the user.
//
// UpdatedAt is the later of the latest task update and the latest
// message, so a direct-answer follow-up in a task conversation still
// counts as activity. Preview (LOOM-45) is looked up per conversation via
// MessageLister — one query per distinct conversation, which is fine at
// this tool's expected scale (design spec: personal, single-user) and
// mirrors handleGetConversation's own reliance on the same interface.
func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	limit, msg := parseListLimit(r.URL.Query().Get("limit"))
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	tasks, err := s.tasks.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list conversations")
		return
	}
	activity, err := s.messages.ListConversationActivity(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list conversations")
		return
	}
	holds, err := s.activeHoldsByTask(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list conversations")
		return
	}
	waits, err := s.waitingSince(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list conversations")
		return
	}
	conversationOf := make(map[string]string, len(tasks))
	for _, t := range tasks {
		conversationOf[t.ID] = t.ConversationID
	}
	heldConversations := holdsByConversation(holds, conversationOf)

	summaries := make(map[string]*conversationSummary, len(activity))
	for _, t := range tasks {
		cur, ok := summaries[t.ConversationID]
		if ok && !t.UpdatedAt.After(cur.UpdatedAt) {
			continue
		}
		summaries[t.ConversationID] = &conversationSummary{
			ConversationID: t.ConversationID,
			WorkspaceID:    t.WorkspaceID,
			Status:         apiTaskStatus(t.Status),
			UpdatedAt:      t.UpdatedAt,
			WaitingSince:   waitingSinceOf(waits, t),
		}
	}
	for _, a := range activity {
		cur, ok := summaries[a.ConversationID]
		if !ok {
			summaries[a.ConversationID] = &conversationSummary{
				ConversationID: a.ConversationID,
				Status:         string(registry.TaskStatusCompleted),
				UpdatedAt:      a.LastMessageAt,
			}
			continue
		}
		if a.LastMessageAt.After(cur.UpdatedAt) {
			cur.UpdatedAt = a.LastMessageAt
		}
	}

	out := make([]conversationSummary, 0, len(summaries))
	for _, c := range summaries {
		out = append(out, *c)
	}
	// Ties broken by id, so a limit's cut is the same on every request.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ConversationID < out[j].ConversationID
	})
	more := false
	if limit > 0 && len(out) > limit {
		out, more = out[:limit], true
	}
	now := time.Now()
	for i := range out {
		messages, err := s.messages.ListMessagesByConversation(r.Context(), out[i].ConversationID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not list conversations")
			return
		}
		if len(messages) > 0 {
			out[i].Preview = firstMessagePreview(messages[0].Content)
		}
		held := heldConversations[out[i].ConversationID]
		out[i].HeldBy, out[i].Watchers = held.heldBy(), held.watchers
		pending, err := s.pendingConfirmationID(r.Context(), out[i].ConversationID, now)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not list conversations")
			return
		}
		out[i].PendingConfirmationID = pending
	}

	writeJSON(w, http.StatusOK, listConversationsResponse{Conversations: out, HasMore: more})
}

// pendingConfirmationID returns the id of conversationID's newest offer
// still pending and not past its deadline at now, or "" (LOOM-267): one
// past its deadline no longer runs on a yes, though its row is only
// settled by the next message.
func (s *Server) pendingConfirmationID(ctx context.Context, conversationID string, now time.Time) (string, error) {
	confirmations, err := s.messages.ListConfirmationsByConversation(ctx, conversationID)
	if err != nil {
		return "", err
	}
	// Oldest first: the last match is the newest.
	id := ""
	for _, c := range confirmations {
		if c.Status == registry.ConfirmationPending && !now.After(c.ExpiresAt) {
			id = c.ID
		}
	}
	return id, nil
}

type conversationTask struct {
	ID          string     `json:"id"`
	WorkspaceID string     `json:"workspace_id"`
	Kind        string     `json:"kind"`
	AgentType   string     `json:"agent_type"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	// Command and ExitCode are a command task's (LOOM-71/72); the
	// failure fields are a failed task's (LOOM-77). All omitted when
	// empty.
	Command       string `json:"command,omitempty"`
	ExitCode      *int   `json:"exit_code,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	ErrorClass    string `json:"error_class,omitempty"`
	OutputTail    string `json:"output_tail,omitempty"`
	// Output is what a one_shot task printed on stdout (LOOM-351),
	// bounded and redacted; omitted for every other kind.
	Output string `json:"output,omitempty"`
	// Attention is the prompt a needs-attention task is stopped at
	// (LOOM-97), for a client to show with its options.
	Attention *registry.Attention `json:"attention,omitempty"`
	// Hold is who drives the task from a terminal, if anyone: its active
	// drive hold, or null (LOOM-267).
	Hold *holdResponse `json:"hold"`
	// WatchHolds are the sessions attached to the task read-only: its
	// active watch holds, oldest first; empty when nobody watches
	// (LOOM-271). Never the drive hold.
	WatchHolds []*holdResponse `json:"watch_holds"`
	// WaitingSince is when the task began to wait on the user, while it
	// is needs_attention or awaiting_input and the conversation's newest:
	// earlier than UpdatedAt if one prompt replaced another (LOOM-322).
	WaitingSince *time.Time `json:"waiting_since,omitempty"`
}

type messageSummary struct {
	ID      string `json:"id"`
	Role    string `json:"role"`
	Content string `json:"content"`
	TaskID  string `json:"task_id,omitempty"`
	// DispatchID is the dispatch job the message belongs to (LOOM-80).
	DispatchID string    `json:"dispatch_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type getConversationResponse struct {
	ConversationID string             `json:"conversation_id"`
	Tasks          []conversationTask `json:"tasks"`
	Messages       []messageSummary   `json:"messages"`
	// Dispatches is every dispatch job of the conversation, oldest first
	// (LOOM-80): a client reopening a conversation sees a turn still in
	// flight, or one that failed, here.
	Dispatches []dispatchResponse `json:"dispatches"`
	// Confirmations is every offer the router made in the conversation
	// and how it was answered, oldest first (LOOM-123): a card with
	// Approve and Deny under the offer's reply, by dispatch_id.
	Confirmations []confirmationResponse `json:"confirmations"`
	// HasMore says earlier messages remain; NextBefore is the before=
	// value that fetches them. Messages page like a task transcript
	// (?limit=, ?before=<message id>), but with no default limit: without
	// ?limit= every message comes back and HasMore is false.
	HasMore    bool   `json:"has_more"`
	NextBefore string `json:"next_before,omitempty"`
}

type confirmationResponse struct {
	ID         string `json:"id"`
	DispatchID string `json:"dispatch_id,omitempty"`
	Kind       string `json:"kind"`
	TargetID   string `json:"target_id,omitempty"`
	TargetName string `json:"target_name,omitempty"`
	AgentType  string `json:"agent_type,omitempty"`
	Command    string `json:"command,omitempty"`
	// WorkspaceName is the workspace's name, as target_name is the
	// target's (renamed from "workspace" before 1.0, API v1 freeze
	// review item 10).
	WorkspaceName string `json:"workspace_name,omitempty"`
	GitRemote     string `json:"git_remote,omitempty"`
	Status        string `json:"status"`
	// StatusReason says why a yes was refused afterwards (status
	// denied, LOOM-216); absent otherwise.
	StatusReason string     `json:"status_reason,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ExpiresAt    time.Time  `json:"expires_at"`
	ResolvedAt   *time.Time `json:"resolved_at,omitempty"`
}

// handleGetConversation returns a conversation's full task history (every
// Task row sharing this conversation_id, oldest first) plus its message
// transcript (LOOM-31: every Message row sharing this conversation_id,
// oldest first) — TaskLister.ListTasks's and MessageLister.
// ListMessagesByConversation's own orders, respectively. A conversation_id
// matching zero tasks AND zero messages is a 404, not an empty response —
// unlike handleListConversations, this is a "fetch one thing" endpoint. A
// conversation that only ever produced answer_directly replies has
// messages but no tasks, and must still resolve to 200.
//
// Messages page (api/README.md, "Lists and paging"): ?limit= returns the
// latest limit messages, still oldest first, and ?before=<message id>
// only those before it; has_more and next_before lead to the rest. Tasks,
// dispatches and confirmations are always complete.
func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	limit, msg := parseListLimit(r.URL.Query().Get("limit"))
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	before := r.URL.Query().Get("before")

	tasks, err := s.tasks.ListTasks(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch conversation")
		return
	}
	holds, err := s.activeHoldsByTask(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch conversation")
		return
	}
	waits, err := s.waitingSince(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch conversation")
		return
	}

	out := make([]conversationTask, 0)
	for _, t := range tasks {
		if t.ConversationID != id {
			continue
		}
		out = append(out, conversationTask{
			ID:            t.ID,
			WorkspaceID:   t.WorkspaceID,
			Kind:          string(t.Kind),
			AgentType:     t.AgentType,
			Status:        apiTaskStatus(t.Status),
			CreatedAt:     t.CreatedAt,
			UpdatedAt:     t.UpdatedAt,
			StartedAt:     t.StartedAt,
			CompletedAt:   t.CompletedAt,
			Command:       t.Command,
			ExitCode:      t.ExitCode,
			FailureReason: t.FailureReason,
			ErrorClass:    string(t.ErrorClass),
			OutputTail:    t.OutputTail,
			Output:        t.Output,
			Attention:     t.Attention,
			Hold:          newHoldResponse(holds[t.ID].drive),
			WatchHolds:    newHoldResponses(holds[t.ID].watch),
			WaitingSince:  waitingSinceOf(waits, t),
		})
	}

	messages, err := s.messages.ListMessagesByConversation(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch conversation")
		return
	}
	msgOut := make([]messageSummary, 0, len(messages))
	for _, m := range messages {
		msgOut = append(msgOut, messageSummary{
			ID:         m.ID,
			Role:       string(m.Role),
			Content:    m.Content,
			TaskID:     m.TaskID,
			DispatchID: m.DispatchID,
			CreatedAt:  m.CreatedAt,
		})
	}

	dispatches, err := s.dispatcher.ListByConversation(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch conversation")
		return
	}
	dispatchOut := make([]dispatchResponse, 0, len(dispatches))
	for _, d := range dispatches {
		dispatchOut = append(dispatchOut, newDispatchResponse(d))
	}

	confirmations, err := s.messages.ListConfirmationsByConversation(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch conversation")
		return
	}
	now := time.Now()
	confOut := make([]confirmationResponse, 0, len(confirmations))
	for _, c := range confirmations {
		status := c.Status
		// Past its deadline, an offer no longer runs on a yes, though its
		// row is only settled by the next message.
		if status == registry.ConfirmationPending && now.After(c.ExpiresAt) {
			status = registry.ConfirmationExpired
		}
		confOut = append(confOut, confirmationResponse{
			ID: c.ID, DispatchID: c.DispatchID, Kind: c.Kind, TargetID: c.TargetID, TargetName: c.TargetName,
			AgentType: c.AgentType, Command: c.Command, WorkspaceName: c.Workspace, GitRemote: c.GitRemote,
			Status: string(status), StatusReason: c.StatusReason, CreatedAt: c.CreatedAt, ExpiresAt: c.ExpiresAt, ResolvedAt: c.ResolvedAt,
		})
	}

	// A conversation is only truly unknown if it has neither task
	// history nor any logged messages — an answer_directly-only
	// conversation (LOOM-31) has messages but zero tasks, and must not
	// 404.
	if len(out) == 0 && len(msgOut) == 0 && len(dispatchOut) == 0 {
		writeError(w, http.StatusNotFound, "no such conversation")
		return
	}

	more, nextBefore := false, ""
	if before != "" {
		idx := slices.IndexFunc(msgOut, func(m messageSummary) bool { return m.ID == before })
		if idx < 0 {
			writeError(w, http.StatusBadRequest, "before names no message of this conversation")
			return
		}
		msgOut = msgOut[:idx]
	}
	if limit > 0 && len(msgOut) > limit {
		msgOut, more = msgOut[len(msgOut)-limit:], true
		nextBefore = msgOut[0].ID
	}

	writeJSON(w, http.StatusOK, getConversationResponse{ConversationID: id, Tasks: out, Messages: msgOut, Dispatches: dispatchOut,
		Confirmations: confOut, HasMore: more, NextBefore: nextBefore})
}

type attachTargetInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Host string `json:"host"`
	User string `json:"user"`
}

type attachInfoResponse struct {
	TaskID      string `json:"task_id"`
	TmuxSession string `json:"tmux_session"`
	// TmuxSocket and AttachCommand (LOOM-93): Loomux sessions live on
	// their own tmux server, so a bare `tmux attach` won't find them.
	TmuxSocket    string           `json:"tmux_socket"`
	AttachCommand string           `json:"attach_command"`
	Target        attachTargetInfo `json:"target"`
	// AgentArgs are the model and effort the task was launched with
	// (LOOM-307): its target's pin then, "" for what wasn't pinned.
	AgentArgs agentArgsJSON `json:"agent_args"`
	// Persona is the persona the task was launched as (LOOM-350), "" for
	// none.
	Persona string `json:"persona"`
	// AttachCommands are the ways a person attaches from their own
	// machine (LOOM-178): a plugin's (kubectl, docker) for a machine it
	// made, and the plain ssh form for every remote target.
	AttachCommands []attachCommandResponse `json:"attach_commands"`
	// Hold is who drives the task from a terminal, if anyone: its active
	// drive hold, or null (LOOM-267).
	Hold *holdResponse `json:"hold"`
	// WatchHolds are the sessions attached to the task read-only: its
	// active watch holds, oldest first; empty when nobody watches
	// (LOOM-271).
	WatchHolds []*holdResponse `json:"watch_holds"`
}

// handleAttachInfo resolves a task down to the target+session a human
// would SSH into to attach and watch/take over (design spec §4) —
// task -> its workspace -> that workspace's target. Returns the stored
// data as-is, without probing whether the tmux session is still actually
// alive (matching this API's other endpoints, which are thin
// passthroughs over registry state rather than live target probes): a
// completed/reaped/crashed task's info is still returned, and the client
// discovers a dead session the same way a human always would — the
// attach attempt itself.
func (s *Server) handleAttachInfo(w http.ResponseWriter, r *http.Request) {
	info, ok := s.attachInfoFor(w, r, r.PathValue("id"), true)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// attachInfoFor resolves task id's attach-info. On failure it writes the
// response (404 for an unknown task) and reports false.
//
// commands says whether it carries the commands to attach with
// (attach_command and attach_commands). They are writable: whoever runs
// one can type into the pane. So a watch takeover asks for none
// (LOOM-271): the writable commands are then not built at all, and a
// plugin isn't asked for its own. It gets the read-only ones instead,
// from setReadOnlyAttach (LOOM-272).
func (s *Server) attachInfoFor(w http.ResponseWriter, r *http.Request, id string, commands bool) (attachInfoResponse, bool) {
	task, err := s.attachInfo.GetTask(r.Context(), id)
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such task")
		return attachInfoResponse{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch task")
		return attachInfoResponse{}, false
	}
	if task.Kind == registry.TaskKindOneShot {
		// Headless (LOOM-351): no pane to attach to, watch or take over.
		writeErrorCode(w, http.StatusConflict, codeNoPane, "a one-shot task runs headless and has no pane to attach to; its output is on the task")
		return attachInfoResponse{}, false
	}

	ws, err := s.attachInfo.GetWorkspace(r.Context(), task.WorkspaceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not resolve task's workspace")
		return attachInfoResponse{}, false
	}

	target, err := s.attachInfo.GetTarget(r.Context(), ws.TargetID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not resolve workspace's target")
		return attachInfoResponse{}, false
	}

	holds, err := s.activeHoldsByTask(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch task's hold")
		return attachInfoResponse{}, false
	}

	attachCommand, attachCommands := "", []attachCommandResponse{}
	if commands {
		attachCommand = targets.AttachCommand(s.tmuxSocketName(), task.TmuxSession)
		attachCommands = s.attachCommandsFor(r.Context(), target, task.TmuxSession)
	}

	return attachInfoResponse{
		TaskID:         task.ID,
		TmuxSession:    task.TmuxSession,
		TmuxSocket:     s.tmuxSocketName(),
		AttachCommand:  attachCommand,
		AttachCommands: attachCommands,
		Hold:           newHoldResponse(holds[task.ID].drive),
		WatchHolds:     newHoldResponses(holds[task.ID].watch),
		Target: attachTargetInfo{
			ID:   target.ID,
			Name: target.Name,
			Kind: string(target.Kind),
			Host: target.Host,
			User: target.User,
		},
		AgentArgs: newAgentArgsJSON(task.AgentArgs),
		Persona:   task.Persona,
	}, true
}

type taskUpdateEvent struct {
	TaskID      string    `json:"task_id"`
	WorkspaceID string    `json:"workspace_id"`
	Status      string    `json:"status"`
	UpdatedAt   time.Time `json:"updated_at"`
	// FailureReason/ErrorClass are set when Status is failed (LOOM-77).
	FailureReason string `json:"failure_reason,omitempty"`
	ErrorClass    string `json:"error_class,omitempty"`
}

// handleStream serves GET /api/v1/conversations/{id}/stream (LOOM-21):
// Server-Sent Events reporting task status transitions for one
// conversation, so a client can watch a dispatch progress, and (LOOM-80)
// dispatch_update events for its dispatch jobs, which carry the reply
// once a job succeeds (see sendDispatchUpdates), and (LOOM-121)
// message_added events for messages logged while it is open (see
// sendMessagesAdded). No 404 for an unknown conversation_id: a client may
// open the stream before ever calling dispatch, to catch the very first
// transition. Implemented as a polling loop against TaskLister (the same
// seam LOOM-18's conversation endpoints use) rather than a push-based
// event bus — this repo's established minimal-machinery style (see e.g.
// completion detection's own idle-heuristic tier) — diffing the
// conversation's latest task by (id, status, updated_at) each tick.
// Stays open until the client disconnects or the request context ends;
// it does not auto-close on a terminal task status, so a client can keep
// watching across multiple turns of a long-lived conversation.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	id := r.PathValue("id")
	// The stream ends with its session: at once on logout or revoke, and
	// at the next heartbeat if it expired (LOOM-144).
	sess := sessionFromContext(r.Context())
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer s.streams.add(sess.ID, cancel)()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	// The baselines are taken now, before the client can see the 200
	// (LOOM-137): what exists at connect is the past, and everything after
	// is reported. Taken on the first poll tick instead, a turn that
	// started and finished in that first interval looked "already
	// finished" and its terminal update was never sent. Messages first:
	// that baseline writes nothing; the dispatch one reports jobs already
	// in flight, flushing only after its query.
	// A baseline whose query fails comes back nil: it is tried once more
	// now, and failing again is taken on the first poll tick as before,
	// with that tick's narrower window.
	messagesSeen := s.sendMessagesAdded(ctx, w, flusher, id, nil)
	if messagesSeen == nil {
		messagesSeen = s.sendMessagesAdded(ctx, w, flusher, id, nil)
	}
	dispatchSeen := s.sendDispatchUpdates(ctx, w, flusher, id, nil)
	if dispatchSeen == nil {
		dispatchSeen = s.sendDispatchUpdates(ctx, w, flusher, id, nil)
	}
	// The holds there at connect (LOOM-267), reported only as they change.
	holdsSeen := s.holdsBaseline(ctx, w, flusher, id)
	if holdsSeen == nil {
		holdsSeen = s.holdsBaseline(ctx, w, flusher, id)
	}
	flusher.Flush()

	poll := time.NewTicker(s.streamPollInterval)
	defer poll.Stop()
	heartbeat := time.NewTicker(s.streamHeartbeat)
	defer heartbeat.Stop()

	var lastSent *taskUpdateEvent
	// dispatchSeen (above) holds each job's last reported (status,
	// updated_at), so a job is reported whenever it changes (LOOM-80);
	// jobs already finished at connect are recorded unreported. Likewise
	// messagesSeen holds every message reported or there at connect
	// (LOOM-121). Both also hold a cursor, so a poll reads only what's
	// new (LOOM-145).
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if !s.sessionStillValid(ctx, sess) {
				return
			}
			fmt.Fprint(w, ": heartbeat\n\n")
			flusher.Flush()
		case <-poll.C:
			dispatchSeen = s.sendDispatchUpdates(ctx, w, flusher, id, dispatchSeen)
			messagesSeen = s.sendMessagesAdded(ctx, w, flusher, id, messagesSeen)
			tasks, err := s.conversationTasks(ctx, id)
			if err != nil {
				continue
			}
			holdsSeen = s.sendTaskHolds(ctx, w, flusher, tasks, holdsSeen)
			ev := latestTaskEvent(tasks)
			if ev == nil {
				continue
			}
			if lastSent != nil && *lastSent == *ev {
				continue
			}
			lastSent = ev
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: task_update\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// messageAddedEvent is the data of a stream's `event: message_added`
// (LOOM-121): a message was logged to the conversation. A client
// refetches the conversation to show it; it matters most for an agent's
// late reply, which no dispatch the client follows carries.
type messageAddedEvent struct {
	MessageID string    `json:"message_id"`
	TaskID    string    `json:"task_id,omitempty"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

// messageCursor is what a stream knows of its conversation's messages:
// every one reported or there at connect, and the last one read, from
// which the next poll reads on (LOOM-145).
type messageCursor struct {
	seen map[string]bool
	last string
}

// sendMessagesAdded reports conversationID's messages not yet seen, and
// returns the cursor moved past them. The first call (cur nil) records
// what is there unreported: only messages logged while the stream is
// open are news. A failed read returns cur unchanged.
func (s *Server) sendMessagesAdded(ctx context.Context, w http.ResponseWriter, flusher http.Flusher,
	conversationID string, cur *messageCursor) *messageCursor {
	var messages []*registry.Message
	var err error
	if s.streamQ != nil {
		after := ""
		if cur != nil {
			after = cur.last
		}
		messages, err = s.streamQ.ListMessagesAfter(ctx, conversationID, after)
	} else {
		messages, err = s.messages.ListMessagesByConversation(ctx, conversationID)
	}
	if err != nil {
		return cur
	}
	first := cur == nil
	if first {
		cur = &messageCursor{seen: make(map[string]bool, len(messages))}
	}
	for _, m := range messages {
		cur.last = m.ID
		if cur.seen[m.ID] {
			continue
		}
		cur.seen[m.ID] = true
		if first {
			continue
		}
		data, err := json.Marshal(messageAddedEvent{MessageID: m.ID, TaskID: m.TaskID,
			Role: string(m.Role), CreatedAt: m.CreatedAt})
		if err != nil {
			continue
		}
		fmt.Fprintf(w, "event: message_added\ndata: %s\n\n", data)
		flusher.Flush()
	}
	return cur
}

// holdsBaseline is a stream's first sendTaskHolds: what conversationID's
// tasks are held by at connect, unreported; nil if it couldn't be read.
func (s *Server) holdsBaseline(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, conversationID string) holdCursor {
	tasks, err := s.conversationTasks(ctx, conversationID)
	if err != nil {
		return nil
	}
	return s.sendTaskHolds(ctx, w, flusher, tasks, nil)
}

// conversationTasks returns conversationID's tasks, for a stream's poll.
func (s *Server) conversationTasks(ctx context.Context, conversationID string) ([]*registry.Task, error) {
	if s.streamQ != nil {
		return s.streamQ.ListTasksByConversation(ctx, conversationID)
	}
	all, err := s.tasks.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	var tasks []*registry.Task
	for _, t := range all {
		if t.ConversationID == conversationID {
			tasks = append(tasks, t)
		}
	}
	return tasks, nil
}

// latestTaskEvent finds the most-recently-updated of a conversation's
// tasks (mirroring handleListConversations' own grouping logic, scoped
// to one conversation) and reports it as a taskUpdateEvent; nil when the
// conversation has no task yet.
func latestTaskEvent(tasks []*registry.Task) *taskUpdateEvent {
	var latest *registry.Task
	for _, t := range tasks {
		if latest == nil || t.UpdatedAt.After(latest.UpdatedAt) {
			latest = t
		}
	}
	if latest == nil {
		return nil
	}
	return &taskUpdateEvent{
		TaskID:        latest.ID,
		WorkspaceID:   latest.WorkspaceID,
		Status:        apiTaskStatus(latest.Status),
		UpdatedAt:     latest.UpdatedAt,
		FailureReason: latest.FailureReason,
		ErrorClass:    string(latest.ErrorClass),
	}
}

// taskHoldEvent is the data of a stream's `event: task_hold` (LOOM-267,
// LOOM-271): the holds on a task of the conversation changed. It carries
// them as they now are.
//
// Hold is the task's drive hold, or null, and EndedReason why the drive
// hold it had before ended (absent when it had none, or still has the
// same one): the task was taken, taken from its holder, or given back.
// WatchHolds are its watch holds, oldest first: a watcher came or went.
// A watcher's coming or going never changes Hold or sets EndedReason.
type taskHoldEvent struct {
	TaskID      string          `json:"task_id"`
	Hold        *holdResponse   `json:"hold"`
	WatchHolds  []*holdResponse `json:"watch_holds"`
	EndedReason string          `json:"ended_reason,omitempty"`
}

// holdsSeen is what a stream last saw of one task's holds: its active
// drive hold's id ("" for none), and its active watch holds' ids, in
// order and joined.
type holdsSeen struct {
	drive string
	watch string
}

// holdCursor is what a stream last saw of its conversation's holds, by
// task id; a task with none isn't in it.
type holdCursor map[string]holdsSeen

// sendTaskHolds reports the changes to the holds on tasks (one
// conversation's) since cur, and returns what it saw (LOOM-267): a
// task's drive hold taken, stolen or ended, and (LOOM-271) a watch hold
// on it taken or ended. A renewal is no change: the hold is the same.
// Like task_update, it compares what is there at each poll, so a hold
// taken and given back between two polls isn't reported: nothing changed
// in between as far as a client showing who holds what can tell. The
// first call (cur nil) records what is there unreported. A failed read
// returns cur unchanged.
func (s *Server) sendTaskHolds(ctx context.Context, w http.ResponseWriter, flusher http.Flusher,
	tasks []*registry.Task, cur holdCursor) holdCursor {
	if s.taskHolds == nil {
		return holdCursor{}
	}
	holds, err := s.activeHoldsByTask(ctx)
	if err != nil {
		return cur
	}
	next := make(holdCursor)
	for _, t := range tasks {
		of := holds[t.ID]
		if of.drive == nil && len(of.watch) == 0 {
			continue
		}
		var seen holdsSeen
		if of.drive != nil {
			seen.drive = of.drive.ID
		}
		ids := make([]string, 0, len(of.watch))
		for _, h := range of.watch {
			ids = append(ids, h.ID)
		}
		seen.watch = strings.Join(ids, ",")
		next[t.ID] = seen
	}
	if cur == nil {
		return next
	}
	// The conversation's tasks in order, then any task seen before that
	// isn't listed now.
	ids := make([]string, 0, len(tasks))
	for _, t := range tasks {
		ids = append(ids, t.ID)
	}
	var gone []string
	for id := range cur {
		if !slices.Contains(ids, id) {
			gone = append(gone, id)
		}
	}
	sort.Strings(gone)
	for _, taskID := range append(ids, gone...) {
		prev, now := cur[taskID], next[taskID]
		if prev == now {
			continue
		}
		// A task no longer listed isn't in next, whatever holds it still
		// has: it is reported as held and watched by nobody.
		ev := taskHoldEvent{TaskID: taskID, WatchHolds: []*holdResponse{}}
		if now.drive != "" {
			ev.Hold = newHoldResponse(holds[taskID].drive)
		}
		if now.watch != "" {
			ev.WatchHolds = newHoldResponses(holds[taskID].watch)
		}
		if prev.drive != "" && prev.drive != now.drive {
			// Why the drive hold it had ended: released, expired,
			// taken_back, taken_over (a steal), ... Left out if it can't
			// be read.
			if ended, err := s.taskHolds.GetHold(ctx, prev.drive); err == nil && !ended.Active() {
				ev.EndedReason = string(ended.EndedReason)
			}
		}
		data, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		fmt.Fprintf(w, "event: task_hold\ndata: %s\n\n", data)
		flusher.Flush()
	}
	return next
}

type versionResponse struct {
	ServerVersion string `json:"server_version"`
	APIVersion    string `json:"api_version"`
}

// handleHealth is the cheap, unauthenticated liveness/readiness probe
// (LOOM-105). It reports degraded/unhealthy when core dependencies fail,
// but it does not perform expensive per-target probes.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if s.health == nil {
		writeError(w, http.StatusServiceUnavailable, "health checker not configured")
		return
	}
	result := s.health.Shallow(r.Context())
	status := http.StatusOK
	if result.Status == health.StatusUnhealthy {
		status = http.StatusServiceUnavailable
	} else if result.Status == health.StatusDegraded {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, result)
}

// handleHealthDeep is authenticated because it performs probing work and
// returns per-target detail that could help an attacker map the
// deployment. It extends the shallow check with target reachability and
// sidecar SOCKS5 connectivity.
func (s *Server) handleHealthDeep(w http.ResponseWriter, r *http.Request) {
	if s.health == nil {
		writeError(w, http.StatusServiceUnavailable, "health checker not configured")
		return
	}
	result := s.health.Deep(r.Context())
	status := http.StatusOK
	if result.Status == health.StatusUnhealthy {
		status = http.StatusServiceUnavailable
	} else if result.Status == health.StatusDegraded {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, result)
}

// handleVersion is unauthenticated — clients need to be able to check
// compatibility (design spec §10 axis 1, axis 4) before they've logged
// in, and version strings aren't sensitive.
func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, versionResponse{ServerVersion: version.Version, APIVersion: APIVersion})
}

// handleNoRoute answers an /api/v1 request no route matches with the
// usual {error, code} body instead of ServeMux's plain text (LOOM-161).
// h is ServeMux's own answer: it tells a path no route has (404) from a
// method the path's routes don't take (405, with its Allow header).
func (s *Server) handleNoRoute(w http.ResponseWriter, r *http.Request, h http.Handler) {
	rec := &noRouteRecorder{header: http.Header{}, status: http.StatusOK}
	h.ServeHTTP(rec, r)
	if rec.status == http.StatusMethodNotAllowed {
		if allow := rec.header.Values("Allow"); len(allow) > 0 {
			w.Header()["Allow"] = allow
		}
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeError(w, http.StatusNotFound, "no such API endpoint")
}

// noRouteRecorder keeps the status and headers ServeMux's 404/405
// handler writes, and drops its plain-text body.
type noRouteRecorder struct {
	header http.Header
	status int
}

func (r *noRouteRecorder) Header() http.Header         { return r.header }
func (r *noRouteRecorder) WriteHeader(status int)      { r.status = status }
func (r *noRouteRecorder) Write(b []byte) (int, error) { return len(b), nil }

type unsupportedVersionResponse struct {
	errorResponse
	SupportedVersions []string `json:"supported_versions"`
}

func (s *Server) handleUnsupportedAPIPath(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotFound, unsupportedVersionResponse{
		errorResponse:     errorResponse{Error: "unsupported or unknown API path", Code: codeUnsupportedAPIVersion},
		SupportedVersions: []string{APIVersion},
	})
}

// newStaticHandler serves a built SPA from dir: a request that maps to a
// real file under dir is served as-is via http.FileServer (correct
// Content-Type from the file extension); anything else — no such file,
// or the path is a directory (including the root "/") — falls back to
// dir/index.html, so a browser refresh on a client-side route (e.g.
// /conversations/abc123, React Router) gets the SPA shell instead of a
// 404 (design spec web-client-design.md, "Hosting / serving
// integration"). Uses http.Dir.Open (not a raw os.Stat) specifically
// because it already rejects ".." path elements — a traversal attempt
// falls into the same "no such file" branch as any other unknown path
// and gets the SPA shell, never an out-of-dir file.
//
// The fallback serves index.html via http.ServeContent directly rather
// than delegating to fileServer with a rewritten request path: net/http's
// own serveFile has a built-in special case that 301-redirects any
// request whose path ends in "/index.html" to "./" (URL canonicalization,
// so /foo/index.html and /foo/ aren't two live URLs for the same page) —
// rewriting every fallback request's path to literally "/index.html" and
// handing it back to fileServer would hit that special case on every
// single fallback and redirect-loop forever.
func newStaticHandler(dir func() string) http.HandlerFunc {
	serveIndex := func(w http.ResponseWriter, r *http.Request, root http.Dir) {
		f, err := root.Open("/index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		html, err := io.ReadAll(f)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		// Revalidated on every load: after a deploy an old index.html
		// would point at asset hashes that no longer exist. By its
		// content, not its date: a rollback serves an older file, which a
		// browser asking by date would take for unchanged.
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Security-Policy", appCSP(inlineScriptHashes(html)))
		sum := sha256.Sum256(html)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
		http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(html))
	}
	// serveFallback answers a path that isn't a file. Only a client-side
	// route gets the SPA shell (LOOM-158): a missing asset — anything
	// under /assets/, or any path whose last segment has an extension,
	// like a chunk from the bundle before a web update — is a 404, so
	// the browser sees a failed load it can retry rather than HTML
	// served as JavaScript.
	serveFallback := func(w http.ResponseWriter, r *http.Request, root http.Dir) {
		if r.URL.Path != "/index.html" &&
			(strings.HasPrefix(r.URL.Path, "/assets/") || path.Ext(r.URL.Path) != "") {
			http.NotFound(w, r)
			return
		}
		serveIndex(w, r, root)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", appCSP(nil))
		// Read per request: a web update (LOOM-118) swaps the directory.
		root := http.Dir(dir())
		f, err := root.Open(r.URL.Path)
		if err != nil {
			serveFallback(w, r, root)
			return
		}
		info, statErr := f.Stat()
		f.Close()
		if statErr != nil || info.IsDir() || r.URL.Path == "/index.html" {
			serveFallback(w, r, root)
			return
		}
		// Vite names every built asset by its content hash, so one never
		// changes under its name.
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.FileServer(root).ServeHTTP(w, r)
	}
}

type sessionContextKey struct{}

// requireAuth gates next behind a valid Bearer session token: missing/
// malformed header, unknown token, or one past its sliding-expiration
// window all fail closed with 401. A valid session's LastUsedAt is
// refreshed on every request (the sliding half of "sliding expiration").
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "missing or malformed Authorization header")
			return
		}

		sess, err := s.sessions.GetSessionByTokenHash(r.Context(), hashToken(token))
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "invalid or expired session")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not verify session")
			return
		}

		if s.sessionExpired(sess, s.now()) {
			_ = s.sessions.DeleteSession(r.Context(), sess.ID) // opportunistic cleanup
			writeError(w, http.StatusUnauthorized, "invalid or expired session")
			return
		}

		now := s.now().UTC()
		if err := s.sessions.TouchSession(r.Context(), sess.ID, now); err != nil {
			writeError(w, http.StatusInternalServerError, "could not refresh session")
			return
		}
		sess.LastUsedAt = now

		ctx := context.WithValue(r.Context(), sessionContextKey{}, sess)
		next(w, r.WithContext(ctx))
	}
}

func sessionFromContext(ctx context.Context) *registry.Session {
	sess, _ := ctx.Value(sessionContextKey{}).(*registry.Session)
	return sess
}

// bearerToken reads the Authorization header's Bearer token. The scheme
// is case-insensitive (RFC 9110 §11.1, LOOM-175): "bearer x" is the same
// header as "Bearer x".
func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}

// targetResponse is a registry.Target as clients see it. ssh_key_ref is
// no longer part of the API (API v1 freeze review, item 1): nothing ever
// read it — SSH keys come from the mounted secret — so a target's stored
// value is kept but neither shown nor settable.
type targetResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Host string `json:"host"`
	User string `json:"user"`
	// WorkspaceRoot bounds where dynamic workspaces are provisioned
	// (LOOM-90); empty means $HOME/loomux-workspaces on the target.
	WorkspaceRoot string `json:"workspace_root"`
	// PermissionMode: empty (each agent-type's default), auto,
	// accept_edits or manual (accept-edits before 1.0; still accepted).
	PermissionMode string `json:"permission_mode"`
	// AgentArgs are the model and effort each agent type is launched with
	// here (LOOM-307), keyed by agent type; {} when none is pinned.
	AgentArgs map[string]agentArgsJSON `json:"agent_args"`
	// Personas are the personas a dispatch may launch each agent type as
	// here (LOOM-350), keyed by agent type; {} when none is allowed.
	Personas map[string][]string `json:"personas"`
	// The target's policy (LOOM-89): purpose (personal, work or empty),
	// the only agent types allowed there (empty: all), and whether new
	// workspaces, shell commands and unconfirmed new work are allowed.
	Purpose             string   `json:"purpose"`
	AllowedAgentTypes   []string `json:"allowed_agent_types"`
	AllowProvision      bool     `json:"allow_provision"`
	AllowShell          bool     `json:"allow_shell"`
	RequireConfirmation bool     `json:"require_confirmation"`
	// Relay is what the router models may see of this target's work:
	// "full", "last_message", "none", or "" for its purpose's default;
	// RelayEffective is what applies (a work machine's default is none).
	Relay          string `json:"relay"`
	RelayEffective string `json:"relay_effective"`
	// KeepIdleSessions: the idle reaper leaves this target's sessions
	// open however long they wait for a follow-up (LOOM-227).
	KeepIdleSessions bool `json:"keep_idle_sessions"`
	// SSHPort overrides the SSH config's port when non-zero (LOOM-114).
	SSHPort int `json:"ssh_port"`
	// PinnedHostKeys are the host keys pinned through the API (LOOM-114),
	// by type and fingerprint; empty when the target relies on the
	// mounted known_hosts.
	PinnedHostKeys []hostKeyResponse `json:"pinned_host_keys"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	// SSHMode is "managed" for a target reached with a Loomux SSH key and
	// no ssh_config (LOOM-138), "config" for one reached through the
	// deployment's mounted SSH config.
	SSHMode string `json:"ssh_mode"`
	// SSHKey is a managed target's key, public parts only; null otherwise.
	SSHKey *targetSSHKeyResponse `json:"ssh_key"`
	// SSHProxy is "default" (the server's LOOMUX_SSH_PROXY, or for a
	// config-mode target the SSH config's) or "none".
	SSHProxy string `json:"ssh_proxy"`
	// Ready says the target's latest probe, newer than its last change,
	// reached it and ran tmux; NextStep, when not ready, is what to do:
	// pin_host_key, authorize_key or test_connection.
	Ready    bool    `json:"ready"`
	NextStep *string `json:"next_step"`
	// Health is the target's last health probe (LOOM-86); null when it
	// has never been probed.
	Health *targetHealthResponse `json:"health"`
	// Plugin is the machine a plugin made (LOOM-178); null for a
	// registered host.
	Plugin *targetPluginResponse `json:"plugin"`
}

// targetHealthResponse is a target's last health probe (LOOM-86).
type targetHealthResponse struct {
	// Status is "healthy" or "unhealthy"; Error says why when unhealthy.
	Status      string `json:"status"`
	Reachable   bool   `json:"reachable"`
	Error       string `json:"error,omitempty"`
	LatencyMS   int64  `json:"latency_ms"`
	TmuxVersion string `json:"tmux_version"`
	// DiskFreeBytes is free space on the workspace root's filesystem;
	// null when unknown.
	DiskFreeBytes *int64    `json:"disk_free_bytes"`
	LastProbedAt  time.Time `json:"last_probed_at"`
}

func newTargetHealthResponse(h *registry.TargetHealth) *targetHealthResponse {
	out := &targetHealthResponse{
		Status: "healthy", Reachable: h.Reachable, Error: h.Error, LatencyMS: h.Latency.Milliseconds(),
		TmuxVersion: h.TmuxVersion, LastProbedAt: h.ProbedAt,
	}
	if h.Error != "" {
		out.Status = "unhealthy"
	}
	if h.DiskFreeBytes >= 0 {
		free := h.DiskFreeBytes
		out.DiskFreeBytes = &free
	}
	return out
}

func newTargetResponse(t *registry.Target) targetResponse {
	return targetResponse{
		ID:                  t.ID,
		Name:                t.Name,
		Kind:                string(t.Kind),
		Host:                t.Host,
		User:                t.User,
		WorkspaceRoot:       t.WorkspaceRoot,
		PermissionMode:      apiEnum(t.PermissionMode),
		AgentArgs:           agentArgsResponse(t.AgentArgs),
		Personas:            personasResponse(t.Personas),
		Purpose:             t.Policy.Purpose,
		AllowedAgentTypes:   append([]string{}, t.Policy.AllowedAgentTypes...),
		AllowProvision:      !t.Policy.NoProvision,
		AllowShell:          !t.Policy.NoShell,
		RequireConfirmation: t.Policy.RequireConfirmation,
		Relay:               t.Policy.Relay,
		RelayEffective:      t.Policy.EffectiveRelay(),
		KeepIdleSessions:    t.Policy.KeepIdleSessions,
		SSHPort:             t.SSHPort,
		PinnedHostKeys:      pinnedHostKeys(t),
		SSHMode:             sshMode(t),
		SSHProxy:            apiSSHProxy(t.SSHProxy),
		CreatedAt:           t.CreatedAt,
		UpdatedAt:           t.UpdatedAt,
	}
}

// targetRequest is the create/update body. It deliberately has no id
// field: ids are server-minted (see handleCreateTarget), so a client
// that sends one has it ignored rather than silently honoured.
type targetRequest struct {
	// Name, Kind, Host and User are required on a create; on a PUT,
	// omitted (or "") keeps what's stored (LOOM-256), except that a
	// target turned local has no host or user.
	Name string `json:"name"`
	Kind string `json:"kind"`
	Host string `json:"host"`
	User string `json:"user"`
	// WorkspaceRoot is optional (LOOM-119): omitted on a PUT keeps what's
	// stored, an explicit "" clears it.
	WorkspaceRoot *string `json:"workspace_root"`
	// PermissionMode is optional the same way.
	PermissionMode *string `json:"permission_mode"`
	// AgentArgs pin each agent type's model and effort (LOOM-307).
	// Optional the same way; given, it replaces the whole map, so an
	// agent type left out is unpinned. An entry with both fields empty
	// pins nothing.
	AgentArgs *map[string]agentArgsJSON `json:"agent_args"`
	// Personas allow-list, per agent type, the personas a dispatch may
	// launch it as here (LOOM-350). Optional the same way; given, it
	// replaces the whole map, so an agent type left out allows none.
	Personas *map[string][]string `json:"personas"`
	// The policy fields (LOOM-89) are optional the same way; on a create,
	// omitted means allowed.
	Purpose             *string   `json:"purpose"`
	AllowedAgentTypes   *[]string `json:"allowed_agent_types"`
	AllowProvision      *bool     `json:"allow_provision"`
	AllowShell          *bool     `json:"allow_shell"`
	RequireConfirmation *bool     `json:"require_confirmation"`
	// Relay is optional the same way: "" sets the purpose's default.
	Relay *string `json:"relay"`
	// KeepIdleSessions is optional the same way; on a create, omitted
	// means the reaper may close the target's idle sessions.
	KeepIdleSessions *bool `json:"keep_idle_sessions"`
	// SSHPort is optional the same way (LOOM-114); 0 means the SSH
	// config's port.
	SSHPort *int `json:"ssh_port"`
	// SSHKeyID makes the target managed with that Loomux SSH key
	// (LOOM-138); "" returns it to the SSH config. Optional the same way.
	SSHKeyID *string `json:"ssh_key_id"`
	// GenerateSSHKey makes a new key for the target and uses it.
	GenerateSSHKey bool `json:"generate_ssh_key"`
	// SSHProxy is "default" or "none" (managed targets only); optional
	// the same way.
	SSHProxy *string `json:"ssh_proxy"`
	// Plugin asks a plugin for the machine (LOOM-178): then kind must be
	// remote (or omitted) and host, user, ssh_port, ssh_key_id,
	// generate_ssh_key, ssh_proxy and workspace_root must be absent;
	// the plugin sets them. Create only.
	Plugin *targetPluginRequest `json:"plugin"`
}

// sshMode is targetResponse.SSHMode.
func sshMode(t *registry.Target) string {
	if t.Managed() {
		return "managed"
	}
	return "config"
}

// apiSSHProxy is Target.SSHProxy as the API spells it.
func apiSSHProxy(p string) string {
	if p == "" {
		return "default"
	}
	return p
}

type listTargetsResponse struct {
	Targets []targetResponse `json:"targets"`
	// LocalTargets says whether this server allows targets of kind
	// "local" (LOOM-183): with LOOMUX_LOCAL_TARGETS=off (LOOM-141)
	// registering one is a 400, and a client offering the choice needs to
	// know before it asks.
	LocalTargets bool `json:"local_targets"`
}

// decodeTargetRequest reads a create/update body into a registry.Target
// (ID left for the caller to set) and validates it with Target.Validate —
// the one validation path every entry point shares (LOOM-65). It writes
// the error response itself and reports whether the caller should
// continue.
func (s *Server) decodeTargetRequest(w http.ResponseWriter, r *http.Request, base *registry.Target) (target *registry.Target, generateKey bool, plugin *targetPluginRequest, ok bool) {
	var req targetRequest
	if !readJSON(w, r, &req) {
		return nil, false, nil, false
	}
	if req.Plugin != nil {
		if base != nil {
			writeError(w, http.StatusBadRequest, "plugin can only be given when creating a target")
			return nil, false, nil, false
		}
		for field, given := range map[string]bool{
			"host": req.Host != "", "user": req.User != "", "ssh_port": req.SSHPort != nil, "ssh_key_id": req.SSHKeyID != nil,
			"generate_ssh_key": req.GenerateSSHKey, "ssh_proxy": req.SSHProxy != nil, "workspace_root": req.WorkspaceRoot != nil,
		} {
			if given {
				writeError(w, http.StatusBadRequest, field+": the plugin sets it; leave it out when creating a machine")
				return nil, false, nil, false
			}
		}
		if req.Kind != "" && req.Kind != string(registry.TargetKindRemote) {
			writeError(w, http.StatusBadRequest, "kind must be remote (or omitted) for a machine a plugin makes")
			return nil, false, nil, false
		}
		req.Kind = string(registry.TargetKindRemote)
	}
	target = &registry.Target{}
	// base is the stored target on an update: its fields stand unless the
	// request names them (LOOM-119, LOOM-256).
	if base != nil {
		target.Name, target.Kind, target.Host, target.User = base.Name, base.Kind, base.Host, base.User
		target.SSHKeyRef, target.WorkspaceRoot, target.PermissionMode = base.SSHKeyRef, base.WorkspaceRoot, base.PermissionMode
		target.AgentArgs = base.AgentArgs
		target.Personas = base.Personas
		target.Policy = base.Policy
		target.SSHPort = base.SSHPort
		target.SSHProxy = base.SSHProxy
		if req.Kind == string(registry.TargetKindLocal) {
			target.Host, target.User = "", ""
		}
	}
	if name := strings.TrimSpace(req.Name); name != "" || base == nil {
		target.Name = name
	}
	if req.Kind != "" || base == nil {
		target.Kind = registry.TargetKind(req.Kind)
	}
	if req.Host != "" || base == nil {
		target.Host = req.Host
	}
	if req.User != "" || base == nil {
		target.User = req.User
	}
	if req.SSHPort != nil {
		target.SSHPort = *req.SSHPort
	}
	if req.SSHKeyID != nil && req.GenerateSSHKey {
		writeError(w, http.StatusBadRequest, "give ssh_key_id or generate_ssh_key, not both")
		return nil, false, nil, false
	}
	if req.SSHKeyID != nil {
		target.SSHKeyRef = *req.SSHKeyID
	}
	if req.GenerateSSHKey {
		// Validated as managed; the key is made once the rest is valid.
		target.SSHKeyRef = "generated"
	}
	if req.SSHProxy != nil {
		target.SSHProxy = *req.SSHProxy
		if target.SSHProxy == "default" {
			target.SSHProxy = ""
		}
	} else if !target.Managed() {
		// Back to the SSH config, whose proxy then applies.
		target.SSHProxy = ""
	}
	if req.Purpose != nil {
		target.Policy.Purpose = *req.Purpose
	}
	if req.AllowedAgentTypes != nil {
		target.Policy.AllowedAgentTypes = *req.AllowedAgentTypes
		if len(target.Policy.AllowedAgentTypes) == 0 {
			target.Policy.AllowedAgentTypes = nil
		}
	}
	if req.AllowProvision != nil {
		target.Policy.NoProvision = !*req.AllowProvision
	}
	if req.AllowShell != nil {
		target.Policy.NoShell = !*req.AllowShell
	}
	if req.RequireConfirmation != nil {
		target.Policy.RequireConfirmation = *req.RequireConfirmation
	}
	if req.Relay != nil {
		target.Policy.Relay = *req.Relay
	}
	if req.KeepIdleSessions != nil {
		target.Policy.KeepIdleSessions = *req.KeepIdleSessions
	}
	if req.WorkspaceRoot != nil {
		target.WorkspaceRoot = *req.WorkspaceRoot
	}
	if req.PermissionMode != nil {
		// accept_edits in the API; the legacy accept-edits is still taken
		// for 1.x. The store keeps its spelling.
		target.PermissionMode = strings.ReplaceAll(*req.PermissionMode, "_", "-")
	}
	if req.AgentArgs != nil {
		target.AgentArgs = agentArgsFromRequest(*req.AgentArgs)
	}
	if !s.checkAgentArgs(w, target) {
		return nil, false, nil, false
	}
	if req.Personas != nil {
		target.Personas = personasFromRequest(*req.Personas)
	}
	if !s.checkPersonas(w, target) {
		return nil, false, nil, false
	}
	if req.Plugin != nil {
		// The plugin fills the connection; only the name is checked here.
		if strings.TrimSpace(target.Name) == "" {
			writeError(w, http.StatusBadRequest, "name is required")
			return nil, false, nil, false
		}
	} else if err := target.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false, nil, false
	}
	if target.Kind == registry.TargetKindLocal && !s.localTargets {
		writeError(w, http.StatusBadRequest, "local targets are turned off on this server (LOOMUX_LOCAL_TARGETS=off): their agents would run as the server's own user, with access to its database and keys; register the machine as a remote target instead")
		return nil, false, nil, false
	}
	if s.agentTypes != nil {
		for _, a := range target.Policy.AllowedAgentTypes {
			if !slices.Contains(s.agentTypes, a) {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("allowed_agent_types: unknown agent type %q (known: %s)",
					a, strings.Join(s.agentTypes, ", ")))
				return nil, false, nil, false
			}
		}
	}
	return target, req.GenerateSSHKey, req.Plugin, true
}

// handleCreateTarget registers an execution target. The id is minted
// here rather than accepted from the client (as sessions already do):
// workspaces reference targets by id, and letting a caller choose one
// invites collisions and the hand-minted ids this endpoint exists to
// replace.
func (s *Server) handleCreateTarget(w http.ResponseWriter, r *http.Request) {
	target, generateKey, pluginReq, ok := s.decodeTargetRequest(w, r, nil)
	if !ok {
		return
	}
	if pluginReq != nil {
		s.createMachine(w, r, target, pluginReq)
		return
	}
	target.ID = uuid.NewString()
	var key *registry.SSHKey
	if generateKey {
		if key, ok = s.generateTargetKey(w, r.Context(), target.Name); !ok {
			return
		}
		target.SSHKeyRef = key.ID
	}
	if err := s.targets.CreateTarget(r.Context(), target); err != nil {
		s.discardKey(key)
		writeTargetWriteError(w, err, "create")
		return
	}
	resp, err := s.targetResponseFor(r.Context(), target)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back created target")
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// handleListTargets is how a client discovers the server-assigned ids
// it needs to attach a workspace to a target.
func (s *Server) handleListTargets(w http.ResponseWriter, r *http.Request) {
	targets, err := s.targets.ListTargets(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list targets")
		return
	}
	out, err := s.targetResponses(r.Context(), targets)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read target health")
		return
	}
	writeJSON(w, http.StatusOK, listTargetsResponse{Targets: out, LocalTargets: s.localTargets})
}

// handleUpdateTarget replaces a target's mutable fields wholesale. It is
// the only correction path once any workspace references the target,
// since DeleteTarget refuses with a conflict at that point.
//
// The stored row is re-read afterwards rather than returning the struct
// passed to UpdateTarget: that call fills in UpdatedAt but not
// CreatedAt, so only a read gives the client a canonical row.
func (s *Server) handleUpdateTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, err := s.targets.GetTarget(r.Context(), id)
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such target")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not fetch target")
		return
	}
	target, generateKey, _, ok := s.decodeTargetRequest(w, r, existing)
	if !ok {
		return
	}
	if s.machines != nil && s.machines.IsMachine(r.Context(), id) &&
		(target.Host != existing.Host || target.User != existing.User || target.SSHPort != existing.SSHPort ||
			target.SSHKeyRef != existing.SSHKeyRef || target.SSHProxy != existing.SSHProxy || target.WorkspaceRoot != existing.WorkspaceRoot || generateKey) {
		writeError(w, http.StatusBadRequest, "this target is a machine a plugin made: its host, user, port, key, proxy and workspace root are the plugin's; change its name, permission mode and policy only")
		return
	}
	target.ID = id
	var key *registry.SSHKey
	if generateKey {
		if key, ok = s.generateTargetKey(w, r.Context(), target.Name); !ok {
			return
		}
		target.SSHKeyRef = key.ID
	}
	if err := s.targets.UpdateTarget(r.Context(), target); err != nil {
		s.discardKey(key)
		writeTargetWriteError(w, err, "update")
		return
	}
	if target.Host != existing.Host || target.SSHPort != existing.SSHPort ||
		target.SSHKeyRef != existing.SSHKeyRef || target.SSHProxy != existing.SSHProxy {
		s.forgetScan(id)
	}
	if target.SSHKeyRef != existing.SSHKeyRef {
		s.releaseTargetKey(r.Context(), existing.SSHKeyRef)
	}
	// A managed target at a new address must have that machine's host
	// key confirmed again (LOOM-138): its pin is dropped.
	if target.Managed() && existing.HostKeys != "" && (target.Host != existing.Host || target.SSHPort != existing.SSHPort) {
		hk := s.hostKeys
		if hk == nil {
			hk, _ = s.targets.(HostKeyStore)
		}
		if hk == nil || hk.SetTargetHostKeys(r.Context(), id, "") != nil {
			writeError(w, http.StatusInternalServerError, "target updated, but its old host key pin could not be dropped; unpin it")
			return
		}
	}

	stored, err := s.targets.GetTarget(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back updated target")
		return
	}
	resp, err := s.targetResponseFor(r.Context(), stored)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back updated target")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleDeleteTarget removes a target that nothing references — undoing
// a mistaken registration. A target with workspaces attached is a
// conflict, not a 500: the store's foreign key is doing its job and the
// operator needs to be told which it is.
func (s *Server) handleDeleteTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing, _ := s.targets.GetTarget(r.Context(), id)
	if s.machines != nil && existing != nil && s.machines.IsMachine(r.Context(), id) {
		s.deleteMachine(w, r, id)
		return
	}
	if err := s.targets.DeleteTarget(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, registry.ErrNotFound):
			writeError(w, http.StatusNotFound, "no such target")
		case errors.Is(err, registry.ErrConflict):
			writeError(w, http.StatusConflict, "target still has workspaces referencing it")
		default:
			writeError(w, http.StatusInternalServerError, "could not delete target")
		}
		return
	}
	s.forgetScan(id)
	if existing != nil {
		s.releaseTargetKey(r.Context(), existing.SSHKeyRef)
	}
	w.WriteHeader(http.StatusNoContent)
}

// targetAgentResponse is one recorded agent CLI probe result (LOOM-71).
type targetAgentResponse struct {
	AgentType string `json:"agent_type"`
	Available bool   `json:"available"`
	// Path is the absolute path the CLI resolved to, Version what it
	// reported (LOOM-79); empty when unavailable.
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	// AuthStatus is logged_in, logged_out or unknown (LOOM-86); omitted
	// when the CLI wasn't asked.
	AuthStatus string    `json:"auth_status,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
	// Auth is the agent's sign-in as a whole (LOOM-316); omitted when
	// the CLI isn't installed or has no auth check.
	Auth *agentAuthResponse `json:"auth,omitempty"`
}

// agentAuthResponse is an agent's sign-in on a target (LOOM-316): only
// fixed words, short allow-listed words, times, the reset text the agent
// showed, and how to attach to its sign-in session. Never the auth
// check's output, the account's email or the sign-in pane.
type agentAuthResponse struct {
	// State is the one word to show (registry.TargetAgent.SignInState):
	// logged_in, logged_out, expired, rate_limited or unknown.
	State string `json:"state"`
	// Method, Plan and ExpiresAt are what the CLI's own check said: how
	// it is signed in ("claude.ai", "api_key", "chatgpt"), the account's
	// plan ("max") and when the sign-in ends.
	Method    string     `json:"method,omitempty"`
	Plan      string     `json:"plan,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Problem is the sign-in screen a turn last stopped at, RateLimit the
	// usage limit one last hit; each until a turn finishes normally.
	Problem   *agentSignInProblemResponse `json:"problem,omitempty"`
	RateLimit *agentRateLimitResponse     `json:"rate_limit,omitempty"`
	// SignIn is the session Loomux opened for a person to sign the CLI
	// in, while it is open.
	SignIn *agentSignInSessionResponse `json:"sign_in,omitempty"`
}

type agentSignInProblemResponse struct {
	// Kind is expired, invalid_credentials or signed_out.
	Kind       string    `json:"kind"`
	ObservedAt time.Time `json:"observed_at"`
}

type agentRateLimitResponse struct {
	ObservedAt time.Time `json:"observed_at"`
	// Resets is when the agent said the limit resets, as it put it.
	Resets string `json:"resets,omitempty"`
}

type agentSignInSessionResponse struct {
	TmuxSession string    `json:"tmux_session"`
	StartedAt   time.Time `json:"started_at"`
	// AttachCommand is the tmux command to run on the target;
	// AttachCommands the ways to get there and run it, as attach-info's.
	AttachCommand  string                  `json:"attach_command"`
	AttachCommands []attachCommandResponse `json:"attach_commands"`
	// CaptureCommand prints the whole pane, scrollback included, on the
	// target: where a person reads the login URL back when their terminal
	// is too narrow for it (LOOM-317).
	CaptureCommand string `json:"capture_command"`
	// LoginURL is the URL the sign-in CLI printed, read from the visible
	// pane when this call opened or handed back the session (LOOM-317).
	// Empty otherwise: it is not stored, and is never logged. It starts
	// the CLI's OAuth flow; its state and PKCE challenge are not a
	// credential.
	LoginURL string `json:"login_url,omitempty"`
}

type listTargetAgentsResponse struct {
	Agents []targetAgentResponse `json:"agents"`
}

// targetAgentView is one agent's probe result on target, with its sign-in
// (LOOM-316).
func (s *Server) targetAgentView(ctx context.Context, target *registry.Target, a *registry.TargetAgent, now time.Time) targetAgentResponse {
	resp := targetAgentResponse{
		AgentType: a.AgentType, Available: a.Available, Path: a.Path, Version: a.Version,
		AuthStatus: a.AuthStatus, CheckedAt: a.CheckedAt,
	}
	state, session := a.SignInState(now), a.OpenSignInSession(now)
	if state == "" && session == "" {
		return resp
	}
	auth := &agentAuthResponse{State: state, Method: a.AuthMethod, Plan: a.AuthPlan, ExpiresAt: a.AuthExpiresAt}
	if a.SignInProblem != "" && a.SignInProblemAt != nil {
		auth.Problem = &agentSignInProblemResponse{Kind: a.SignInProblem, ObservedAt: *a.SignInProblemAt}
	}
	if a.LimitedAt != nil {
		auth.RateLimit = &agentRateLimitResponse{ObservedAt: *a.LimitedAt, Resets: a.LimitResets}
	}
	if session != "" && target != nil {
		auth.SignIn = &agentSignInSessionResponse{
			TmuxSession: session, StartedAt: *a.SignInStartedAt,
			AttachCommand:  targets.AttachCommand(s.tmuxSocketName(), session),
			AttachCommands: s.attachCommandsFor(ctx, target, session),
			CaptureCommand: targets.CapturePaneCommand(s.tmuxSocketName(), session),
		}
	}
	resp.Auth = auth
	return resp
}

func (s *Server) targetAgentsView(ctx context.Context, target *registry.Target, agents []*registry.TargetAgent) listTargetAgentsResponse {
	now := time.Now()
	out := make([]targetAgentResponse, 0, len(agents))
	for _, a := range agents {
		out = append(out, s.targetAgentView(ctx, target, a, now))
	}
	return listTargetAgentsResponse{Agents: out}
}

// handleListTargetAgents returns which agent CLIs were found on a target
// the last time it was probed. An agent type never probed there is
// simply absent from the list.
func (s *Server) handleListTargetAgents(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	target, err := s.targets.GetTarget(r.Context(), id)
	if err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no such target")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read target")
		return
	}
	agents, err := s.targets.ListTargetAgents(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list target agents")
		return
	}
	writeJSON(w, http.StatusOK, s.targetAgentsView(r.Context(), target, agents))
}

// handleProbeTarget probes the target now — health, then its agent CLIs
// if it answered — records and returns the results (LOOM-86). An
// unreachable target is a 200 whose health says so: the probe worked.
func (s *Server) handleProbeTarget(w http.ResponseWriter, r *http.Request) {
	if s.targetProber == nil {
		writeError(w, http.StatusNotImplemented, "target probing is not configured on this server")
		return
	}
	h, agents, err := s.targetProber.ProbeTarget(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no such target")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not probe target")
		return
	}
	target, _ := s.targets.GetTarget(r.Context(), r.PathValue("id"))
	writeJSON(w, http.StatusOK, probeTargetResponse{
		Health: newTargetHealthResponse(h),
		Agents: s.targetAgentsView(r.Context(), target, agents).Agents,
	})
}

type probeTargetResponse struct {
	Health *targetHealthResponse `json:"health"`
	Agents []targetAgentResponse `json:"agents"`
}

type taskTurnResponse struct {
	ID          string `json:"id"`
	UserMessage string `json:"user_message"`
	// AgentMessage is the agent's own final message for the turn; empty
	// when its completion hook saved none (Pane is then all there is).
	AgentMessage string    `json:"agent_message"`
	Pane         string    `json:"pane"`
	CreatedAt    time.Time `json:"created_at"`
}

type taskTranscriptResponse struct {
	TaskID string             `json:"task_id"`
	Turns  []taskTurnResponse `json:"turns"`
	// HasMore says earlier turns remain; NextBefore is the before= value
	// that fetches them (LOOM-122).
	HasMore    bool   `json:"has_more"`
	NextBefore string `json:"next_before,omitempty"`
}

// Transcript page sizes (LOOM-122): a turn can carry a 256 KiB pane.
const (
	defaultTranscriptPage = 20
	maxTranscriptPage     = 100
)

// handleTaskTranscript returns what each turn of a task produced, oldest
// first (LOOM-91): the message sent, the agent's own final message and
// the pane's scrollback at the turn's end, credentials redacted. It is
// paged, latest turns first (LOOM-122): ?limit= (default 20, at most 100)
// and ?before=<turn id>, from the previous page's next_before.
func (s *Server) handleTaskTranscript(w http.ResponseWriter, r *http.Request) {
	if s.taskTurns == nil {
		writeError(w, http.StatusNotImplemented, "task transcripts are not configured on this server")
		return
	}
	id := r.PathValue("id")
	if _, err := s.taskTurns.GetTask(r.Context(), id); err != nil {
		if errors.Is(err, registry.ErrNotFound) {
			writeError(w, http.StatusNotFound, "no such task")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not fetch task")
		return
	}
	limit := defaultTranscriptPage
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxTranscriptPage {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be a number from 1 to %d", maxTranscriptPage))
			return
		}
		limit = n
	}
	turns, more, err := s.taskTurns.ListTaskTurnsPage(r.Context(), id, r.URL.Query().Get("before"), limit)
	if errors.Is(err, registry.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "before names no turn of this task")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list the task's turns")
		return
	}
	out := taskTranscriptResponse{TaskID: id, Turns: make([]taskTurnResponse, 0, len(turns)), HasMore: more}
	for _, t := range turns {
		out.Turns = append(out.Turns, taskTurnResponse{ID: t.ID, UserMessage: t.UserMessage, AgentMessage: t.AgentMessage,
			Pane: t.Pane, CreatedAt: t.CreatedAt})
	}
	if more && len(turns) > 0 {
		out.NextBefore = turns[0].ID
	}
	writeJSON(w, http.StatusOK, out)
}

// errorResponse is every /api/v1 error body: Error is the human text,
// Code a stable machine-readable name a client can branch on without
// parsing the text (the default for the status, from errorCodeFor, or a
// specific one written with writeErrorCode). See api/README.md, "Errors".
type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// Specific error codes: cases a handler tells apart that a client can act
// on, beyond what the status alone says.
const (
	// codeConversationBusy: POST /api/v1/dispatch's 409 when the
	// conversation already has a dispatch running (the body's dispatch_id
	// names it).
	codeConversationBusy = "conversation_busy"
	// codeIdempotencyConflict: POST /api/v1/dispatch's 422 when the
	// Idempotency-Key was already used for a different request.
	codeIdempotencyConflict = "idempotency_conflict"
	// codeUnsupportedAPIVersion: the 404 for an /api path outside /api/v1.
	codeUnsupportedAPIVersion = "unsupported_api_version"
)

// errorCodeFor is the default code for an error status.
func errorCodeFor(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusUnprocessableEntity:
		return "unprocessable"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusInternalServerError:
		return "internal"
	case http.StatusNotImplemented:
		return "not_implemented"
	case http.StatusBadGateway:
		return "bad_gateway"
	case http.StatusServiceUnavailable:
		return "unavailable"
	}
	return "error"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes an error body with the status's default code.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeErrorCode(w, status, errorCodeFor(status), msg)
}

// writeErrorCode writes an error body with a specific code.
func writeErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorResponse{Error: msg, Code: code})
}

// apiTaskStatus is a task status as the API spells it: snake_case, like
// the API's other enums ("awaiting_input", "needs_attention",
// "human_takeover"). The store keeps its own spelling (API v1 freeze
// review, item 9).
func apiTaskStatus(s registry.TaskStatus) string {
	return apiEnum(string(s))
}

// apiEnum spells a stored enum value the API's way: snake_case
// ("accept-edits" → "accept_edits"). Agent-type names such as
// "claude-code" are identifiers, not enums, and keep their spelling.
func apiEnum(s string) string {
	return strings.ReplaceAll(s, "-", "_")
}
