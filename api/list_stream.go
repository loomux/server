package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/Loomux/server/registry"
)

// conversationHolds is what a conversation shows of the holds on its
// tasks, on its list row and in the list stream's conversation_holds.
type conversationHolds struct {
	// drive is the drive hold on one of its tasks: the newest taken,
	// should there be more than one. nil when nobody drives.
	drive *registry.TaskHold
	// watchers is how many watch holds its tasks have (LOOM-271).
	watchers int
}

// heldBy is the holder as a client sees it, nil for none.
func (c conversationHolds) heldBy() *heldBy {
	if c.drive == nil {
		return nil
	}
	return &heldBy{ClientKind: c.drive.ClientKind, ClientLabel: c.drive.ClientLabel, Since: c.drive.AcquiredAt}
}

// holdsByConversation groups each task's holds by conversation;
// conversationOf is each held task's conversation id. A conversation
// with none isn't in it.
func holdsByConversation(holds map[string]holdsOnTask, conversationOf map[string]string) map[string]conversationHolds {
	out := make(map[string]conversationHolds)
	for taskID, of := range holds {
		conversationID, ok := conversationOf[taskID]
		if !ok || (of.drive == nil && len(of.watch) == 0) {
			continue
		}
		c := out[conversationID]
		c.watchers += len(of.watch)
		// Two taken at the same instant: the higher id, so it's the same
		// one every time.
		if h := of.drive; h != nil && (c.drive == nil || h.AcquiredAt.After(c.drive.AcquiredAt) ||
			(h.AcquiredAt.Equal(c.drive.AcquiredAt) && h.ID > c.drive.ID)) {
			c.drive = h
		}
		out[conversationID] = c
	}
	return out
}

// conversationHoldsEvent is the data of the list stream's
// `event: conversation_holds` (LOOM-323): who drives and how many watch
// one conversation, as its GET /conversations row now says it. Unlike
// the row's, both fields are always there: held_by is null and watchers
// 0 once the last one leaves.
type conversationHoldsEvent struct {
	ConversationID string  `json:"conversation_id"`
	HeldBy         *heldBy `json:"held_by"`
	Watchers       int     `json:"watchers"`
}

// handleListStream serves GET /api/v1/stream (LOOM-323;
// docs/design/tui-client-design.md, L1): Server-Sent Events about every
// conversation, for a client that shows the list, so it needn't open one
// stream per row. It carries conversation_holds, each time a
// conversation's holder or number of watchers changes.
//
// Like handleStream it polls and compares, so holds there at connect
// aren't reported, and one taken and given back between two polls isn't
// either. The baseline is taken before the client sees the 200: a client
// that reads the list once the stream is open is never left showing an
// older state than the stream's last poll. It ends with its session, as a
// conversation's stream does (LOOM-144).
func (s *Server) handleListStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	sess := sessionFromContext(r.Context())
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer s.streams.add(sess.ID, cancel)()
	// Logged out or revoked after requireAuth and before add: nothing
	// would have ended this stream before its first heartbeat.
	if !s.sessionStillValid(ctx, sess) {
		writeError(w, http.StatusUnauthorized, "invalid or expired session")
		return
	}

	conversationOf := map[string]string{}
	seen, err := s.currentConversationHolds(ctx, conversationOf)
	if err != nil {
		// Without a baseline a change could go unreported: the client
		// tries again.
		writeError(w, http.StatusInternalServerError, "could not read holds")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	poll := time.NewTicker(s.streamPollInterval)
	defer poll.Stop()
	heartbeat := time.NewTicker(s.streamHeartbeat)
	defer heartbeat.Stop()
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
			now, err := s.currentConversationHolds(ctx, conversationOf)
			if err != nil {
				continue // compared again at the next poll
			}
			for _, ev := range changedConversationHolds(seen, now) {
				data, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				fmt.Fprintf(w, "event: conversation_holds\ndata: %s\n\n", data)
				flusher.Flush()
			}
			seen = now
		}
	}
}

// currentConversationHolds reads the active holds by conversation.
// conversationOf caches each held task's conversation, which never
// changes, across a stream's polls: a poll reads the active holds and
// any newly held task, never the whole tasks table (LOOM-145). Tasks no
// longer held are dropped from it.
func (s *Server) currentConversationHolds(ctx context.Context, conversationOf map[string]string) (map[string]conversationHolds, error) {
	holds, err := s.activeHoldsByTask(ctx)
	if err != nil {
		return nil, err
	}
	for taskID := range conversationOf {
		if _, held := holds[taskID]; !held {
			delete(conversationOf, taskID)
		}
	}
	for taskID := range holds {
		if _, known := conversationOf[taskID]; known {
			continue
		}
		task, err := s.attachInfo.GetTask(ctx, taskID)
		if errors.Is(err, registry.ErrNotFound) {
			continue // deleted since, and its holds with it
		}
		if err != nil {
			return nil, err
		}
		conversationOf[taskID] = task.ConversationID
	}
	return holdsByConversation(holds, conversationOf), nil
}

// changedConversationHolds is one event per conversation whose row reads
// differently in now than in prev, by conversation id. A renewed hold is
// the same hold, and one watcher in place of another the same count.
func changedConversationHolds(prev, now map[string]conversationHolds) []conversationHoldsEvent {
	driveID := func(c conversationHolds) string {
		if c.drive == nil {
			return ""
		}
		return c.drive.ID
	}
	var out []conversationHoldsEvent
	add := func(id string) {
		if p, n := prev[id], now[id]; driveID(p) != driveID(n) || p.watchers != n.watchers {
			out = append(out, conversationHoldsEvent{ConversationID: id, HeldBy: n.heldBy(), Watchers: n.watchers})
		}
	}
	for id := range now {
		add(id)
	}
	for id := range prev {
		if _, still := now[id]; !still {
			add(id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ConversationID < out[j].ConversationID })
	return out
}
