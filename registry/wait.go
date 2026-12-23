package registry

import "time"

// WaitKind is what a Wait waits on the user for (LOOM-322).
type WaitKind string

const (
	// WaitOffer: the router offered to do something and waits for a yes
	// or no (a Confirmation).
	WaitOffer WaitKind = "offer"
	// WaitPrompt: an agent is stopped at a prompt (needs-attention).
	WaitPrompt WaitKind = "prompt"
	// WaitAwaiting: an agent's turn ended and it waits for a reply
	// (awaiting-input).
	WaitAwaiting WaitKind = "awaiting"
	// WaitFailed: the conversation's latest dispatch failed or was
	// interrupted, and nothing has been sent since.
	WaitFailed WaitKind = "failed"
)

// WaitCloseReason is how a Wait ended.
type WaitCloseReason string

const (
	// WaitAnswered: the user replied, chose, approved, denied or retried.
	// A reply counts even if it found the agent's session gone.
	WaitAnswered WaitCloseReason = "answered"
	// WaitExpired: an offer ran out of time, or a restart forgot it.
	WaitExpired WaitCloseReason = "expired"
	// WaitEnded: anything else: taken over, cancelled, deleted, or
	// superseded by another task of the conversation.
	WaitEnded WaitCloseReason = "ended"
)

// Wait is one stretch of time a conversation waited on the user, kept so
// that a past day can show it (LOOM-322). The store writes it in the
// transaction of the change that opens or closes it; nothing else does.
type Wait struct {
	ID             string
	ConversationID string
	Kind           WaitKind
	// WorkspaceID is the waiting task's workspace; for an offer or a
	// failed dispatch, that of the conversation's newest task when it
	// opened, empty with none. The workspace may be gone since.
	WorkspaceID string
	// TaskID is set for WaitPrompt and WaitAwaiting, DispatchID for
	// WaitFailed, ConfirmationID for WaitOffer.
	TaskID         string
	DispatchID     string
	ConfirmationID string
	OpenedAt       time.Time
	// ClosedAt is nil, and CloseReason empty, while it is open.
	ClosedAt    *time.Time
	CloseReason WaitCloseReason
}
