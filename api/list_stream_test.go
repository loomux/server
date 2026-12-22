package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Loomux/server/api"
	"github.com/Loomux/server/registry"
)

// LOOM-323: GET /api/v1/stream, the list-level stream. It reports who
// holds and who watches each conversation as that changes, in the words
// of a GET /conversations row, so a client showing the list follows them
// all on one connection.

const listStreamPoll = 20 * time.Millisecond

// conversationHoldsEvent is the data of `event: conversation_holds`.
type conversationHoldsEvent struct {
	ConversationID string          `json:"conversation_id"`
	HeldBy         json.RawMessage `json:"held_by"`
	Watchers       *int            `json:"watchers"`
}

// openListStream opens GET /api/v1/stream and fails unless it is a 200.
func openListStream(t *testing.T, baseURL, token string) *bufio.Reader {
	t.Helper()
	resp := authedRequest(t, http.MethodGet, baseURL+"/api/v1/stream", token, nil)
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open list stream: %d", resp.StatusCode)
	}
	return bufio.NewReader(resp.Body)
}

// expectHolds reads the next event and checks it: conv is held by label
// ("" for nobody: held_by null) and watched by watchers.
func expectHolds(t *testing.T, r *bufio.Reader, what, conv, label string, watchers int) {
	t.Helper()
	raw := readSSEEventWithTimeout(t, r, 3*time.Second)
	if raw.Event != "conversation_holds" {
		t.Fatalf("%s: event %q %s, want conversation_holds", what, raw.Event, raw.Data)
	}
	var ev conversationHoldsEvent
	if err := json.Unmarshal([]byte(raw.Data), &ev); err != nil {
		t.Fatalf("%s: %s: %v", what, raw.Data, err)
	}
	if ev.Watchers == nil || ev.HeldBy == nil {
		t.Fatalf("%s: %s; want held_by and watchers always there", what, raw.Data)
	}
	got := ""
	if string(ev.HeldBy) != "null" {
		var by struct {
			ClientLabel string    `json:"client_label"`
			Since       time.Time `json:"since"`
		}
		if err := json.Unmarshal(ev.HeldBy, &by); err != nil || by.Since.IsZero() {
			t.Fatalf("%s: held_by = %s (%v)", what, ev.HeldBy, err)
		}
		got = by.ClientLabel
	}
	if ev.ConversationID != conv || got != label || *ev.Watchers != watchers {
		t.Fatalf("%s: %s; want %s held by %q with %d watchers", what, raw.Data, conv, label, watchers)
	}
}

func (h *holdServer) take(taskID, token string, body map[string]any) string {
	h.t.Helper()
	status, took := h.post(taskID+"/takeover", token, body)
	if status != http.StatusOK {
		h.t.Fatalf("takeover of %s: %d %+v", taskID, status, took)
	}
	return took.Hold.ID
}

func (h *holdServer) giveBack(taskID, token, holdID string) {
	h.t.Helper()
	if status, rel := h.post(taskID+"/release", token, map[string]string{"hold_id": holdID}); status != http.StatusOK {
		h.t.Fatalf("release of %s: %d %+v", taskID, status, rel)
	}
}

// One stream follows every conversation: watchers joining and leaving,
// a holder taking, stealing and giving back, each event naming its
// conversation. A renewal changes no row, so it is not an event: the
// event after it is the next real change.
func TestListStream_HoldersAndWatchersComeAndGo(t *testing.T) {
	h := newHoldServer(t, api.WithStreamPollInterval(listStreamPoll))
	h.task("t1", registry.TaskStatusAwaitingInput, "")
	h.task("t2", registry.TaskStatusAwaitingInput, "")
	r := openListStream(t, h.base, h.tokenA)

	w1 := h.take("t1", h.tokenA, map[string]any{"mode": "watch", "client_label": "laptop"})
	expectHolds(t, r, "a watcher joins t1", "conv-t1", "", 1)
	w2 := h.take("t1", h.tokenB, map[string]any{"mode": "watch", "client_label": "desk"})
	expectHolds(t, r, "a second joins t1", "conv-t1", "", 2)
	drive := h.take("t2", h.tokenA, map[string]any{"client_label": "laptop"})
	expectHolds(t, r, "t2 is taken", "conv-t2", "laptop", 0)

	if status, _ := h.post("t2/takeover/heartbeat", h.tokenA, map[string]string{"hold_id": drive}); status != http.StatusOK {
		t.Fatalf("heartbeat: %d", status)
	}
	time.Sleep(10 * listStreamPoll) // a renewal would have been reported by now

	stolen := h.take("t2", h.tokenB, map[string]any{"client_label": "desk", "force": true})
	expectHolds(t, r, "t2 is stolen", "conv-t2", "desk", 0)
	h.giveBack("t1", h.tokenA, w1)
	expectHolds(t, r, "a watcher leaves t1", "conv-t1", "", 1)
	h.giveBack("t1", h.tokenB, w2)
	expectHolds(t, r, "the last leaves t1", "conv-t1", "", 0)
	h.giveBack("t2", h.tokenB, stolen)
	expectHolds(t, r, "t2 is given back", "conv-t2", "", 0)
}

// The event says what the list row says: both of a conversation's tasks
// count, and the newest holder is the one named.
func TestListStream_AgreesWithTheListRow(t *testing.T) {
	h := newHoldServer(t, api.WithStreamPollInterval(listStreamPoll))
	h.task("t1", registry.TaskStatusAwaitingInput, "")
	second := &registry.Task{ID: "t1b", WorkspaceID: h.ws.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
		TmuxSession: "loomux-t1b", Status: registry.TaskStatusAwaitingInput, ConversationID: "conv-t1"}
	if err := h.store.CreateTask(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	r := openListStream(t, h.base, h.tokenA)

	h.take("t1", h.tokenA, map[string]any{"client_label": "laptop"})
	expectHolds(t, r, "the first task is taken", "conv-t1", "laptop", 0)
	time.Sleep(5 * time.Millisecond) // a later acquired_at
	h.take("t1b", h.tokenB, map[string]any{"client_label": "desk"})
	expectHolds(t, r, "the second task is taken", "conv-t1", "desk", 0)
	h.take("t1", h.tokenB, map[string]any{"mode": "watch"})
	expectHolds(t, r, "the first task is watched", "conv-t1", "desk", 1)

	row := h.rowFields("conv-t1")
	var by struct {
		ClientLabel string `json:"client_label"`
	}
	if err := json.Unmarshal(row["held_by"], &by); err != nil || by.ClientLabel != "desk" || string(row["watchers"]) != "1" {
		t.Fatalf("list row = held_by %s, watchers %s; want what the stream said (desk, 1)", row["held_by"], row["watchers"])
	}
}

// Holds there at connect are the past, as on a conversation's stream:
// the first event is the first change.
func TestListStream_Baseline(t *testing.T) {
	h := newHoldServer(t, api.WithStreamPollInterval(listStreamPoll))
	h.task("t1", registry.TaskStatusAwaitingInput, "")
	id := h.take("t1", h.tokenA, map[string]any{"client_label": "laptop"})
	r := openListStream(t, h.base, h.tokenA)
	time.Sleep(10 * listStreamPoll)
	h.giveBack("t1", h.tokenA, id)
	expectHolds(t, r, "given back after connect", "conv-t1", "", 0)
}

// The stream needs a session and ends with it, like a conversation's.
func TestListStream_NeedsItsSession(t *testing.T) {
	h := newHoldServer(t, api.WithStreamPollInterval(listStreamPoll))
	resp := authedRequest(t, http.MethodGet, h.base+"/api/v1/stream", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token: %d, want 401", resp.StatusCode)
	}

	ended := watchEnd(openListStream(t, h.base, h.tokenA))
	other := watchEnd(openListStream(t, h.base, h.tokenB))
	resp = authedRequest(t, http.MethodPost, h.base+"/api/v1/logout", h.tokenA, nil)
	resp.Body.Close()
	if !endsWithin(ended, 5*time.Second) {
		t.Fatal("the logged-out session's stream stayed open")
	}
	if endsWithin(other, 300*time.Millisecond) {
		t.Fatal("a logout ended another session's stream")
	}
}

// revokedAfterAuth is a store whose session is gone right after it
// authenticated the list stream's request.
type revokedAfterAuth struct {
	registry.Store
	armed atomic.Bool
}

func (c *revokedAfterAuth) TouchSession(ctx context.Context, id string, at time.Time) error {
	if err := c.Store.TouchSession(ctx, id, at); err != nil || !c.armed.Load() {
		return err
	}
	return c.Store.DeleteSession(ctx, id)
}

// A session revoked between the stream's authentication and its
// registration, which the revoke then couldn't end, gets no stream.
func TestListStream_RevokedWhileConnecting(t *testing.T) {
	store := &revokedAfterAuth{Store: newTestStore(t)}
	h := newHoldServerOn(t, store, api.WithStreamPollInterval(listStreamPoll))
	store.armed.Store(true)
	resp := authedRequest(t, http.MethodGet, h.base+"/api/v1/stream", h.tokenA, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream of a session revoked while it connected: %d, want 401", resp.StatusCode)
	}
}

// taskReadCounter counts reads of the whole tasks table, and of one task.
type taskReadCounter struct {
	registry.Store
	lists, gets atomic.Int32
}

func (c *taskReadCounter) ListTasks(ctx context.Context) ([]*registry.Task, error) {
	c.lists.Add(1)
	return c.Store.ListTasks(ctx)
}

func (c *taskReadCounter) GetTask(ctx context.Context, id string) (*registry.Task, error) {
	c.gets.Add(1)
	return c.Store.GetTask(ctx, id)
}

// LOOM-145's rule holds here too: a poll never reads the whole tasks
// table, and looks a held task up once, not on every poll.
func TestListStream_PollsNarrowly(t *testing.T) {
	counter := &taskReadCounter{Store: newTestStore(t)}
	h := newHoldServerOn(t, counter, api.WithStreamPollInterval(10*time.Millisecond))
	h.task("t1", registry.TaskStatusAwaitingInput, "")
	r := openListStream(t, h.base, h.tokenA)
	h.take("t1", h.tokenA, map[string]any{"mode": "watch"})
	expectHolds(t, r, "watched", "conv-t1", "", 1)
	counter.lists.Store(0)
	counter.gets.Store(0)
	time.Sleep(200 * time.Millisecond) // many more polls
	if lists, gets := counter.lists.Load(), counter.gets.Load(); lists != 0 || gets != 0 {
		t.Fatalf("idle polls made %d full task reads and %d task lookups, want none", lists, gets)
	}
}
