package registry

import (
	"context"
	"time"
)

// Store is the backend-agnostic interface every storage implementation
// satisfies. It intentionally has no SQL- or driver-specific types in its
// signature so a backend can be swapped without changing callers.
type Store interface {
	CreateTarget(ctx context.Context, t *Target) error
	GetTarget(ctx context.Context, id string) (*Target, error)
	ListTargets(ctx context.Context) ([]*Target, error)
	UpdateTarget(ctx context.Context, t *Target) error
	DeleteTarget(ctx context.Context, id string) error
	// SetTargetAgent records an agent CLI probe result (LOOM-71),
	// replacing any earlier one for the same target + agent type. A target
	// that doesn't exist is ErrConflict; deleting a target deletes its
	// probe results with it.
	SetTargetAgent(ctx context.Context, a *TargetAgent) error
	// ListTargetAgents returns every recorded probe result for targetID,
	// ordered by agent type. A target never probed returns an empty slice.
	ListTargetAgents(ctx context.Context, targetID string) ([]*TargetAgent, error)
	// GetTargetAgent returns targetID's probe result for agentType, or
	// ErrNotFound if it was never probed there (LOOM-316).
	GetTargetAgent(ctx context.Context, targetID, agentType string) (*TargetAgent, error)
	// SetAgentSignInProblem records the sign-in screen a turn of
	// agentType on targetID stopped at (an AgentSignIn* value) and when;
	// "" clears it (LOOM-316). SetAgentRateLimit records the usage limit
	// a turn hit and its reset text; a zero at clears it.
	// ClearAgentTurnIssues clears each of those observed before before (a
	// turn that started then finished normally; one seen since is kept),
	// and is no error when there is none. SetAgentSignInSession records the sign-in session opened for
	// it and when; "" clears it. Each updates the probed row only: none
	// there is ErrNotFound (except ClearAgentTurnIssues), and
	// SetTargetAgent never changes what they wrote.
	SetAgentSignInProblem(ctx context.Context, targetID, agentType, problem string, at time.Time) error
	SetAgentRateLimit(ctx context.Context, targetID, agentType string, at time.Time, resets string) error
	ClearAgentTurnIssues(ctx context.Context, targetID, agentType string, before time.Time) error
	SetAgentSignInSession(ctx context.Context, targetID, agentType, session string, startedAt time.Time) error
	// SetTargetHealth records a target's latest health probe (LOOM-86),
	// replacing the previous one. A target that doesn't exist is
	// ErrConflict; deleting a target deletes its record with it.
	SetTargetHealth(ctx context.Context, h *TargetHealth) error
	// GetTargetHealth returns targetID's latest health probe, or
	// ErrNotFound if it has never been probed.
	GetTargetHealth(ctx context.Context, targetID string) (*TargetHealth, error)
	// ListTargetHealth returns every recorded health probe, one per
	// probed target, in no particular order (LOOM-122: GET /targets in one
	// query rather than one per target).
	ListTargetHealth(ctx context.Context) ([]*TargetHealth, error)

	CreateWorkspace(ctx context.Context, w *Workspace) error
	GetWorkspace(ctx context.Context, id string) (*Workspace, error)
	GetWorkspaceByName(ctx context.Context, name string) (*Workspace, error)
	ListWorkspaces(ctx context.Context) ([]*Workspace, error)
	UpdateWorkspace(ctx context.Context, w *Workspace) error
	// UpdateWorkspaceIf reads workspace id, lets apply check and change it,
	// and writes it back atomically: no other write lands in between. An
	// error from apply (a *ConflictError when the check fails) aborts with
	// nothing written and is returned as is; a missing workspace is
	// ErrNotFound (LOOM-318).
	UpdateWorkspaceIf(ctx context.Context, id string, apply func(*Workspace) error) error
	// UpdateWorkspaceIfWithTasks is UpdateWorkspaceIf whose apply also
	// sees the workspace's tasks, read in the same transaction (LOOM-325):
	// a check on them (none still open) holds for the write. A task
	// created meanwhile, a launch, can't land between the check and the
	// write, so a workspace isn't set idle with it running.
	UpdateWorkspaceIfWithTasks(ctx context.Context, id string, apply func(*Workspace, []*Task) error) error
	// SetWorkspaceRollingSummary replaces (never appends to) a workspace's
	// rolling summary field.
	SetWorkspaceRollingSummary(ctx context.Context, id, summary string) error
	DeleteWorkspace(ctx context.Context, id string) error
	// DeleteWorkspaceAndTasks deletes a workspace together with every
	// task in it (their turns with them; messages keep their text, losing
	// only the task link) in one transaction (LOOM-70). ErrNotFound for an
	// unknown id; ErrConflict, deleting nothing, while a credential is
	// still scoped to the workspace.
	DeleteWorkspaceAndTasks(ctx context.Context, id string) error

	CreateTask(ctx context.Context, t *Task) error
	GetTask(ctx context.Context, id string) (*Task, error)
	ListTasksByWorkspace(ctx context.Context, workspaceID string) ([]*Task, error)
	// ListTasks returns every task across every workspace — a
	// conversation isn't pinned to one workspace (the router can route
	// the same conversation_id to a different workspace on a later
	// message), so listing/grouping by conversation needs the
	// unfiltered view rather than ListTasksByWorkspace.
	ListTasks(ctx context.Context) ([]*Task, error)
	// ListTasksByConversation returns conversationID's tasks, oldest
	// first; unknown is empty (LOOM-145: a conversation's event stream
	// polls this, not every task).
	ListTasksByConversation(ctx context.Context, conversationID string) ([]*Task, error)
	UpdateTask(ctx context.Context, t *Task) error
	// TransitionTask is a compare-and-set status write (LOOM-262): it
	// writes t's status and the fields that go with a status change
	// (completed_at, exit_code, failure_reason, error_class, output_tail,
	// attention) only while the stored status is still from, and reports
	// whether it did. A status changed meanwhile — a cancel, later a
	// human takeover — is never overwritten by a writer that read the
	// task before the change. reaped_at is left alone: SetTaskReapedAt
	// owns it. ErrNotFound for an unknown id.
	TransitionTask(ctx context.Context, t *Task, from TaskStatus) (applied bool, err error)
	// SetTaskReapedAt records that the idle reaper tore the task's
	// session down, touching nothing else (LOOM-120): a whole-row
	// UpdateTask from the reaper could revert a concurrent status change.
	// Not even updated_at moves (LOOM-322): the task still waits since it
	// did. ErrNotFound for an unknown id.
	SetTaskReapedAt(ctx context.Context, id string, at time.Time) error
	DeleteTask(ctx context.Context, id string) error
	// CreateTaskTurn records one turn of a task (LOOM-91), stamping
	// CreatedAt; a task that doesn't exist is ErrConflict. Deleting a
	// task deletes its turns.
	CreateTaskTurn(ctx context.Context, t *TaskTurn) error
	// ListTaskTurns returns taskID's turns, oldest first; none (or an
	// unknown task) is an empty slice.
	ListTaskTurns(ctx context.Context, taskID string) ([]*TaskTurn, error)
	// ListTaskTurnsPage returns up to limit of taskID's turns, the latest
	// ones recorded before the turn beforeID (any, when empty), oldest
	// first; more reports whether earlier ones remain (LOOM-122). An
	// unknown beforeID is ErrNotFound.
	ListTaskTurnsPage(ctx context.Context, taskID, beforeID string, limit int) (turns []*TaskTurn, more bool, err error)
	// DeleteTaskTurnsBefore deletes every task's turns recorded before
	// cutoff (retention, LOOM-122), returning how many it deleted.
	DeleteTaskTurnsBefore(ctx context.Context, cutoff time.Time) (int, error)

	// CreateMessage and ListMessagesByConversation store the per-turn
	// chat transcript (design spec docs/design/message-logging-design.md).
	// Messages are append-only — there is no update/delete here by
	// design (see registry.Message's doc comment).
	CreateMessage(ctx context.Context, m *Message) error
	// ListMessagesByConversation returns every message for
	// conversationID, oldest first (insertion order). An unknown
	// conversationID returns an empty slice, not an error — mirrors
	// ListTasks's own "conversation isn't a stored entity" stance;
	// there's nothing to 404 on at this layer.
	ListMessagesByConversation(ctx context.Context, conversationID string) ([]*Message, error)
	// ListMessagesAfter returns conversationID's messages stored after
	// the message afterID, in storage order (LOOM-145: a stream reads
	// only what's new). An empty or unknown afterID returns them all.
	ListMessagesAfter(ctx context.Context, conversationID, afterID string) ([]*Message, error)
	// ListConversationActivity returns one ConversationActivity per
	// distinct conversation_id in the message log, in no particular
	// order; an empty log returns an empty slice. It is how a
	// conversation with no tasks at all is discovered (LOOM-62).
	ListConversationActivity(ctx context.Context) ([]*ConversationActivity, error)

	// CreateDispatch, GetDispatch, GetDispatchByIdempotencyKey,
	// ListDispatchesByConversation, ListDispatchesByStatus and
	// TransitionDispatch back dispatch jobs (LOOM-80).
	//
	// CreateDispatch stores d (Status queued, or as given) and, when
	// userMessage is non-nil, that message with DispatchID = d.ID, in one
	// transaction: both or neither. It fails with ErrIdempotencyKeyExists
	// when d.IdempotencyKey is already held, and ErrConversationBusy when
	// d.ConversationID already has a queued or running dispatch.
	CreateDispatch(ctx context.Context, d *Dispatch, userMessage *Message) error
	GetDispatch(ctx context.Context, id string) (*Dispatch, error)
	GetDispatchByIdempotencyKey(ctx context.Context, key string) (*Dispatch, error)
	// ListDispatchesByConversation returns oldest first; unknown is empty.
	ListDispatchesByConversation(ctx context.Context, conversationID string) ([]*Dispatch, error)
	// ListDispatchesAfter returns conversationID's dispatches created
	// after the dispatch afterID, plus those named in also, in creation
	// order (LOOM-145: a stream rereads only new jobs and the ones it
	// last saw unfinished). An empty or unknown afterID returns them all.
	ListDispatchesAfter(ctx context.Context, conversationID, afterID string, also []string) ([]*Dispatch, error)
	// ListDispatchesByStatus returns every dispatch in any of statuses.
	ListDispatchesByStatus(ctx context.Context, statuses ...DispatchStatus) ([]*Dispatch, error)
	// TransitionDispatch writes d's status, reply, error, error class and
	// started/finished times, but only if the stored status is still
	// from; otherwise ErrDispatchStateChanged (ErrNotFound if no such
	// dispatch). It stamps d.UpdatedAt.
	TransitionDispatch(ctx context.Context, d *Dispatch, from DispatchStatus) error
	// DeleteDispatchesFinishedBefore deletes the finished dispatches
	// (succeeded, failed, interrupted) that finished before cutoff
	// (retention, LOOM-193), returning how many it deleted. A queued or
	// running dispatch is never deleted; the messages of a deleted one
	// are kept, no longer naming it. Like every retention delete it
	// works in batches, and on an error still returns how many it
	// deleted before it.
	DeleteDispatchesFinishedBefore(ctx context.Context, cutoff time.Time) (int, error)

	// CreateConfirmation, ResolveConfirmation,
	// ListConfirmationsByConversation and ExpirePendingConfirmations
	// record offers awaiting the user's yes (LOOM-123).
	CreateConfirmation(ctx context.Context, c *Confirmation) error
	// ResolveConfirmation moves a pending confirmation to status, with
	// reason (Confirmation.StatusReason, may be empty); ErrConflict if it
	// isn't pending any more, ErrNotFound if unknown.
	ResolveConfirmation(ctx context.Context, id string, status ConfirmationStatus, reason string) error
	// ListConfirmationsByConversation returns oldest first.
	ListConfirmationsByConversation(ctx context.Context, conversationID string) ([]*Confirmation, error)
	// ExpirePendingConfirmations marks every pending confirmation
	// expired, returning how many: at startup, since a restart forgets
	// the offers themselves.
	ExpirePendingConfirmations(ctx context.Context) (int, error)
	// DeleteConfirmationsResolvedBefore deletes the resolved
	// confirmations (approved, denied, expired) resolved before cutoff
	// (retention, LOOM-193), returning how many it deleted. A pending
	// one is never deleted.
	DeleteConfirmationsResolvedBefore(ctx context.Context, cutoff time.Time) (int, error)

	// CreateTaskHold, AcquireDriveHold, GetTaskHold, GetActiveDriveHold,
	// ListActiveTaskHolds, RenewTaskHold, EndTaskHold, ReleaseTaskHold,
	// ExtendActiveTaskHolds and DeleteTaskHoldsEndedBefore keep holds:
	// leases on a task by an API session (LOOM-263). Times are stored in
	// UTC.
	//
	// CreateTaskHold stores h as an active hold: TTL must be positive,
	// AcquiredAt is stamped now if zero, RenewedAt is AcquiredAt,
	// ExpiresAt is AcquiredAt + TTL, and EndedAt and EndedReason are
	// cleared. A task has at most one active drive hold: a second is
	// ErrTaskHeld, and of several racing creates exactly one succeeds.
	// Watch holds aren't limited. A task that doesn't exist, or an id
	// already used, is ErrConflict. Deleting a task deletes its holds.
	// It never touches the task; a drive hold that goes with a status
	// change is AcquireDriveHold's.
	CreateTaskHold(ctx context.Context, h *TaskHold) error
	// AcquireDriveHold makes h (a drive hold, stamped as by
	// CreateTaskHold) the task's active drive hold and writes t's status
	// change, as one transaction: a human takeover. Like TransitionTask
	// it is a compare-and-set on the task's status: unless the stored
	// status is still from, nothing is written and applied is false.
	// When t.Status differs from from, the task's status (and nothing
	// else of t, which may be older than the row) is written; when they
	// are equal the task is left untouched. A task
	// that already has an active drive hold is ErrTaskHeld, unless
	// replace is set: then that hold is ended with replace as its reason
	// at h.AcquiredAt, and returned as ended. ErrNotFound for an unknown
	// task; h.TaskID must be t.ID.
	AcquireDriveHold(ctx context.Context, h *TaskHold, t *Task, from TaskStatus, replace HoldEndReason) (ended *TaskHold, applied bool, err error)
	// GetTaskHold returns a hold, active or ended; ErrNotFound if unknown.
	GetTaskHold(ctx context.Context, id string) (*TaskHold, error)
	// GetActiveDriveHold returns taskID's active drive hold; ErrNotFound
	// if it has none (or there is no such task).
	GetActiveDriveHold(ctx context.Context, taskID string) (*TaskHold, error)
	// ListActiveTaskHolds returns every hold that hasn't ended, of every
	// task and mode, oldest acquired first; none is an empty slice. A
	// hold past its ExpiresAt is still listed until it is ended.
	ListActiveTaskHolds(ctx context.Context) ([]*TaskHold, error)
	// RenewTaskHold renews an active hold at at (RenewedAt at, ExpiresAt
	// at + its TTL unless it is already later: a renewal never shortens
	// a lease) and returns it. An ended hold is left as it is and
	// returned with ErrHoldEnded; ErrNotFound if unknown.
	RenewTaskHold(ctx context.Context, id string, at time.Time) (*TaskHold, error)
	// EndTaskHold ends an active hold with reason at at and returns it
	// with ended true. A hold that has already ended keeps its own time
	// and reason and is returned with ended false: ending is idempotent,
	// and of several racing enders exactly one sees true. ErrNotFound if
	// unknown. It never touches the task; see ReleaseTaskHold.
	EndTaskHold(ctx context.Context, id string, reason HoldEndReason, at time.Time) (h *TaskHold, ended bool, err error)
	// ReleaseTaskHold ends a hold and hands its task back to automation,
	// as one transaction. With holdID it ends that hold, as EndTaskHold
	// does (ErrNotFound if it is unknown or isn't taskID's); with holdID
	// empty it ends taskID's active drive hold, if it has one. Then,
	// unless the hold named is a watch hold: if the task is left with no
	// active drive hold and is in human-takeover, it becomes
	// awaiting-input and its attention is cleared. A task in any other
	// status keeps it, and so does a task some other drive hold still
	// holds. ErrNotFound for an unknown task.
	ReleaseTaskHold(ctx context.Context, taskID, holdID string, reason HoldEndReason, at time.Time) (*HoldRelease, error)
	// ExtendActiveTaskHolds gives every active hold a full lease counted
	// from from: an ExpiresAt before from + the hold's TTL is moved there
	// (a later one is left). It returns how many it moved. For startup,
	// so that the time the server was down doesn't count against a lease.
	ExtendActiveTaskHolds(ctx context.Context, from time.Time) (int, error)
	// DeleteTaskHoldsEndedBefore deletes the holds that ended before
	// cutoff (retention, as for confirmations), returning how many it
	// deleted. An active hold is never deleted.
	DeleteTaskHoldsEndedBefore(ctx context.Context, cutoff time.Time) (int, error)

	// ListWaits, ListOpenTaskWaits and DeleteWaitsEndedBefore keep the
	// record of waits on the user (LOOM-322). There is no method to
	// write one: the store opens and closes them in the transaction of
	// the change that does.
	//
	//   - An agent task in needs-attention or awaiting-input waits
	//     (prompt, awaiting) while it is its conversation's newest task,
	//     from when its status was written: another task of the
	//     conversation created or written ends the wait. A prompt that
	//     replaces a prompt stays in the same one. Going to running
	//     answers it, and so does failing because a reply found the
	//     agent's session gone or couldn't be sent to it (session_lost,
	//     agent_exited, send_failed, or target_unreachable with a
	//     dispatch sent since it opened in flight). Anything else ends
	//     it. One the task's own turn opened and then finished or
	//     failed, its dispatch still in flight, is dropped: nothing was
	//     asked.
	//   - A dispatch that failed or was interrupted (not cancelled, not
	//     taken_over) waits (failed) until the conversation's next one.
	//   - A pending confirmation waits (offer) until resolved, or its
	//     ExpiresAt if that is earlier, resolved or not.
	//
	// Deleting tasks ends their waits; a waiting task that is then its
	// conversation's newest starts a new one, its updated_at moved to now.
	//
	// ListWaits returns the ended waits that overlap from..to, oldest
	// first, and the time since which none is missing: the latest of
	// when the record began, the last retention cutoff, and the end of
	// any wait already open when the record began, which is never listed.
	ListWaits(ctx context.Context, from, to time.Time) (waits []*Wait, recordedSince time.Time, err error)
	// ListOpenTaskWaits returns every open prompt and awaiting wait, at
	// most one per conversation, those from before the record included.
	ListOpenTaskWaits(ctx context.Context) ([]*Wait, error)
	// DeleteWaitsEndedBefore deletes the waits that ended before cutoff
	// (retention), returning how many it deleted. An open one is kept.
	DeleteWaitsEndedBefore(ctx context.Context, cutoff time.Time) (int, error)

	// SetTargetHostKeys pins (or, with "", unpins) a target's host keys
	// (LOOM-114); ErrNotFound if there's no such target.
	SetTargetHostKeys(ctx context.Context, id, hostKeys string) error

	// CreateDispatchEvent, ListDispatchEventsByConversation and
	// DeleteDispatchEventsBefore keep the audit trail (LOOM-110).
	// CreateDispatchEvent stamps CreatedAt if zero.
	CreateDispatchEvent(ctx context.Context, e *DispatchEvent) error
	// ListDispatchEventsByConversation returns oldest first; unknown is
	// empty.
	ListDispatchEventsByConversation(ctx context.Context, conversationID string) ([]*DispatchEvent, error)
	// DeleteDispatchEventsBefore deletes events recorded before cutoff
	// (retention), returning how many it deleted.
	DeleteDispatchEventsBefore(ctx context.Context, cutoff time.Time) (int, error)

	// CreateCredential, GetCredential, ListCredentials, and
	// DeleteCredential are the vault (design spec §7's second half).
	// Credential.Value is plaintext at this interface's boundary; a
	// backend implementation is responsible for encrypting it at rest
	// and decrypting on read.
	CreateCredential(ctx context.Context, c *Credential) error
	GetCredential(ctx context.Context, id string) (*Credential, error)
	ListCredentials(ctx context.Context) ([]*Credential, error)
	DeleteCredential(ctx context.Context, id string) error
	// ListCredentialInfo lists every credential without its value, and
	// without decrypting anything (LOOM-134): it works with no or a wrong
	// master key, so rows that no longer decrypt can still be found and
	// deleted.
	ListCredentialInfo(ctx context.Context) ([]*Credential, error)
	// SetCredentialValue replaces a credential's value (LOOM-134), keeping
	// its name and scope.
	SetCredentialValue(ctx context.Context, id, value string) error

	// CreateSSHKey, GetSSHKey, ListSSHKeys and DeleteSSHKey keep the SSH
	// keys Loomux manages (LOOM-138). CreateSSHKey stamps CreatedAt and
	// encrypts PrivateKey at rest (ErrNoMasterKey without a master key);
	// a duplicate name is ErrConflict. GetSSHKey decrypts it.
	// ListSSHKeys returns every key without PrivateKey, ordered by name,
	// decrypting nothing. DeleteSSHKey is ErrConflict while a target's
	// SSHKeyRef names the key; a target can only name a key that exists
	// (ErrConflict on create or update otherwise).
	CreateSSHKey(ctx context.Context, k *SSHKey) error
	GetSSHKey(ctx context.Context, id string) (*SSHKey, error)
	ListSSHKeys(ctx context.Context) ([]*SSHKey, error)
	DeleteSSHKey(ctx context.Context, id string) error

	// SetRouterTier, ListRouterTiers, DeleteRouterTier and
	// ListRouterSettingsChanges keep the router model tiers set through
	// Settings and their audit trail (LOOM-185). SetRouterTier inserts or
	// replaces t's row and records change in the same transaction,
	// stamping both times; APIKey is encrypted at rest (ErrNoMasterKey
	// without a master key). ListRouterTiers decrypts every row, ordered
	// by tier; a row that doesn't decrypt (or any, without a master key)
	// is returned without APIKey and with the error joined into err (the
	// others still come back).
	// DeleteRouterTier deletes the row and records change, ErrNotFound if
	// there is none. ListRouterSettingsChanges returns up to limit
	// entries, newest first.
	SetRouterTier(ctx context.Context, t *RouterTier, change *RouterSettingsChange) error
	ListRouterTiers(ctx context.Context) ([]*RouterTier, error)
	DeleteRouterTier(ctx context.Context, tier string, change *RouterSettingsChange) error
	ListRouterSettingsChanges(ctx context.Context, limit int) ([]*RouterSettingsChange, error)

	// A session also carries its Label, ClientKind and Origin (LOOM-268),
	// stored as given and returned by every read; a second session with
	// a TokenHash already held is ErrConflict.
	//
	// CreateSession, GetSessionByTokenHash, ListSessions, TouchSession,
	// and DeleteSession back client auth (design spec §9). TouchSession
	// updates LastUsedAt (sliding expiration); a caller with an unknown
	// id gets ErrNotFound, matching every other Update-shaped method
	// here. ListSessions (LOOM-47) backs a "which devices are logged in"
	// view and revoke-by-id, alongside the existing self-revoke-only
	// DeleteSession (already used by /logout for the presented token).
	CreateSession(ctx context.Context, s *Session) error
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error)
	// ListSessions returns every session, ordered most-recently-used
	// first — the order a "revoke a device" UI would want a session
	// list rendered in.
	ListSessions(ctx context.Context) ([]*Session, error)
	TouchSession(ctx context.Context, id string, lastUsedAt time.Time) error
	DeleteSession(ctx context.Context, id string) error
	// DeleteSessionsExpiredBefore deletes the sessions last used before
	// lastUsedBefore, or created before createdBefore unless that is
	// zero (retention, LOOM-193): a caller passes "expired a while ago"
	// under the sliding window and the absolute lifetime. It returns
	// how many it deleted.
	DeleteSessionsExpiredBefore(ctx context.Context, lastUsedBefore, createdBefore time.Time) (int, error)

	// CreatePlugin, GetPlugin, ListPlugins, UpdatePlugin, SetPluginConfig
	// and DeletePlugin keep the installed plugins (LOOM-178). CreatePlugin
	// stamps InstalledAt/UpdatedAt and encrypts Secrets at rest
	// (ErrNoMasterKey if there are any and no master key); a duplicate
	// label is ErrConflict. GetPlugin decrypts Secrets (a row that doesn't
	// decrypt comes back with Secrets nil and ErrNoMasterKey, or the
	// decryption error, joined). ListPlugins returns every plugin ordered by
	// label, decrypting nothing. UpdatePlugin writes status, reason,
	// enabled, version, protocol, capabilities, path and trust, never the
	// configuration; SetPluginConfig replaces the configuration and the
	// secrets (nil or empty secrets store none). Unknown ids are
	// ErrNotFound.
	CreatePlugin(ctx context.Context, p *Plugin) error
	GetPlugin(ctx context.Context, id string) (*Plugin, error)
	ListPlugins(ctx context.Context) ([]*Plugin, error)
	UpdatePlugin(ctx context.Context, p *Plugin) error
	SetPluginConfig(ctx context.Context, id string, config map[string]any, secrets map[string]string) error
	DeletePlugin(ctx context.Context, id string) error

	// CreateEnvironment, GetEnvironment, GetEnvironmentByTarget,
	// ListEnvironments, ListEnvironmentsByPlugin, UpdateEnvironment and
	// DeleteEnvironment keep the machines plugins made (LOOM-178,
	// docs/design/target-providers.md §1.7). CreateEnvironment stamps
	// CreatedAt/UpdatedAt and encrypts HostPrivateKey at rest
	// (ErrNoMasterKey without a key); its target must exist and have no
	// environment yet (ErrConflict). GetEnvironment decrypts the key;
	// the list methods never do. UpdateEnvironment writes status, reason,
	// plugin id and version, image and digest. Unknown ids are
	// ErrNotFound; GetEnvironmentByTarget is ErrNotFound for a target
	// with none. A target with an environment can't be deleted
	// (ErrConflict), nor a plugin that environments still name.
	// CreateEnvironmentWithin is CreateEnvironment admitting the row only
	// while fewer than max environments name its plugin (ErrQuota, and
	// nothing written, otherwise), the count and the insert one atomic
	// step for every connection and process on the store, so two creates
	// can't both take the last place (LOOM-244); max 0 is no limit.
	CreateEnvironment(ctx context.Context, e *Environment) error
	CreateEnvironmentWithin(ctx context.Context, e *Environment, max int) error
	GetEnvironment(ctx context.Context, id string) (*Environment, error)
	GetEnvironmentByTarget(ctx context.Context, targetID string) (*Environment, error)
	ListEnvironments(ctx context.Context) ([]*Environment, error)
	ListEnvironmentsByPlugin(ctx context.Context, pluginID string) ([]*Environment, error)
	UpdateEnvironment(ctx context.Context, e *Environment) error
	DeleteEnvironment(ctx context.Context, id string) error

	// GetSetting and SetSetting keep server-wide settings by key
	// (LOOM-178: the instance id). GetSetting is ErrNotFound for a key
	// never set; SetSetting creates or overwrites.
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error

	Close() error
}
