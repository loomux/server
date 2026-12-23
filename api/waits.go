package api

import (
	"context"
	"net/http"
	"time"

	"github.com/Loomux/server/registry"
)

// WaitStore is what GET /waits and waiting_since read (LOOM-322): the
// record of when each conversation waited on the user.
type WaitStore interface {
	ListWaits(ctx context.Context, from, to time.Time) (waits []*registry.Wait, recordedSince time.Time, err error)
	ListOpenTaskWaits(ctx context.Context) ([]*registry.Wait, error)
}

// WithWaits enables GET /api/v1/waits, and waiting_since on waiting tasks
// and their conversation's list row (LOOM-322).
func WithWaits(ws WaitStore) Option {
	return func(s *Server) { s.userWaits = ws }
}

// maxWaitsRange bounds GET /waits' range, as the list isn't paged.
const maxWaitsRange = 31 * 24 * time.Hour

// waitResponse is one ended wait on the user.
type waitResponse struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	// Kind is offer, prompt, awaiting or failed; CloseReason answered,
	// expired or ended.
	Kind        string    `json:"kind"`
	OpenedAt    time.Time `json:"opened_at"`
	ClosedAt    time.Time `json:"closed_at"`
	CloseReason string    `json:"close_reason"`
	// WorkspaceID may name a workspace deleted since.
	WorkspaceID string `json:"workspace_id,omitempty"`
	// TaskID is set for prompt and awaiting, DispatchID for failed,
	// ConfirmationID for offer.
	TaskID         string `json:"task_id,omitempty"`
	DispatchID     string `json:"dispatch_id,omitempty"`
	ConfirmationID string `json:"confirmation_id,omitempty"`
}

// listWaitsResponse is GET /waits' body.
type listWaitsResponse struct {
	Waits []waitResponse `json:"waits"`
	// RecordedSince is the time from which no wait is missing. It can
	// move forward.
	RecordedSince time.Time `json:"recorded_since"`
}

// handleListWaits serves GET /api/v1/waits?from=&to= (LOOM-322): the
// ended waits that overlap the range, oldest first. An open one isn't
// listed; the conversations say what waits now.
func (s *Server) handleListWaits(w http.ResponseWriter, r *http.Request) {
	if s.userWaits == nil {
		writeError(w, http.StatusNotImplemented, "the record of waits is not configured on this server")
		return
	}
	from, err := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "from must be an RFC 3339 time")
		return
	}
	to, err := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "to must be an RFC 3339 time")
		return
	}
	if !to.After(from) {
		writeError(w, http.StatusBadRequest, "to must be after from")
		return
	}
	if to.Sub(from) > maxWaitsRange {
		writeError(w, http.StatusBadRequest, "from and to must be at most 31 days apart")
		return
	}
	waits, since, err := s.userWaits.ListWaits(r.Context(), from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list waits")
		return
	}
	out := make([]waitResponse, 0, len(waits))
	for _, wt := range waits {
		out = append(out, waitResponse{
			ID: wt.ID, ConversationID: wt.ConversationID, Kind: string(wt.Kind),
			OpenedAt: wt.OpenedAt, ClosedAt: *wt.ClosedAt, CloseReason: string(wt.CloseReason),
			WorkspaceID: wt.WorkspaceID, TaskID: wt.TaskID, DispatchID: wt.DispatchID, ConfirmationID: wt.ConfirmationID,
		})
	}
	writeJSON(w, http.StatusOK, listWaitsResponse{Waits: out, RecordedSince: since})
}

// waitingSince is when each waiting task's wait began, by task id. A wait
// read just before or after the task itself may be for another status, so
// see waitingSinceOf.
func (s *Server) waitingSince(ctx context.Context) (map[string]*registry.Wait, error) {
	if s.userWaits == nil {
		return nil, nil
	}
	waits, err := s.userWaits.ListOpenTaskWaits(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*registry.Wait, len(waits))
	for _, wt := range waits {
		out[wt.TaskID] = wt
	}
	return out, nil
}

// waitingSinceOf is t's waiting_since: when its open wait began, nil
// unless that wait is the kind t's status says it is in. A task that was
// answered and waits again between the two reads shows its old updated_at
// with the new wait's start: later than updated_at, so a client that takes
// the earlier of the two is right, and the next read agrees.
func waitingSinceOf(waits map[string]*registry.Wait, t *registry.Task) *time.Time {
	wt := waits[t.ID]
	if wt == nil {
		return nil
	}
	switch {
	case wt.Kind == registry.WaitPrompt && t.Status == registry.TaskStatusNeedsAttention,
		wt.Kind == registry.WaitAwaiting && t.Status == registry.TaskStatusAwaitingInput:
		return &wt.OpenedAt
	}
	return nil
}
