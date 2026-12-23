package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Loomux/server/api"
	"github.com/Loomux/server/registry"
)

// moveTask writes a task's status as the orchestrator does, and returns
// when.
func moveTask(t *testing.T, store registry.Store, id string, status registry.TaskStatus) time.Time {
	t.Helper()
	task, err := store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	from := task.Status
	task.Status = status
	if applied, err := store.TransitionTask(context.Background(), task, from); err != nil || !applied {
		t.Fatalf("TransitionTask(%s, %s) = %v, %v", id, status, applied, err)
	}
	return task.UpdatedAt
}

func seedWaitTask(t *testing.T, store registry.Store, id, conversationID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.GetWorkspace(ctx, "ws-waits"); errors.Is(err, registry.ErrNotFound) {
		if err := store.CreateTarget(ctx, &registry.Target{ID: "tg-waits", Name: "waits", Kind: registry.TargetKindLocal}); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateWorkspace(ctx, &registry.Workspace{ID: "ws-waits", Name: "waits", Path: "/srv/waits", TargetID: "tg-waits",
			Status: registry.WorkspaceStatusIdle}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CreateTask(ctx, &registry.Task{ID: id, WorkspaceID: "ws-waits", Kind: registry.TaskKindAgent, AgentType: "claude-code",
		TmuxSession: "s-" + id, Status: registry.TaskStatusRunning, ConversationID: conversationID}); err != nil {
		t.Fatal(err)
	}
}

// getWaitsJSON decodes the body of an authenticated GET that must answer want.
func getWaitsJSON(t *testing.T, u, token string, want int, out any) {
	t.Helper()
	resp := authedRequest(t, http.MethodGet, u, token, nil)
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("GET %s = %d, want %d", u, resp.StatusCode, want)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("GET %s: decode: %v", u, err)
		}
	}
}

func waitsURL(base string, from, to string) string {
	return base + "/api/v1/waits?" + url.Values{"from": {from}, "to": {to}}.Encode()
}

// LOOM-322: ended waits by time range, behind auth; one still open isn't
// listed.
func TestListWaits(t *testing.T) {
	srv, _, store := newTestServerWith(t, func(s registry.Store) []api.Option { return []api.Option{api.WithWaits(s)} })
	seedWaitTask(t, store, "t1", "c1")
	opened := moveTask(t, store, "t1", registry.TaskStatusAwaitingInput)
	closed := moveTask(t, store, "t1", registry.TaskStatusRunning)
	moveTask(t, store, "t1", registry.TaskStatusAwaitingInput)

	rfc := func(at time.Time) string { return at.Format(time.RFC3339) }
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	good := waitsURL(srv.URL, rfc(from), rfc(to))
	if resp, err := http.Get(good); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %v, %v; want 401", resp, err)
	}
	token, _ := login(t, srv.URL, testPassword)

	var body struct {
		Waits         []map[string]any `json:"waits"`
		RecordedSince time.Time        `json:"recorded_since"`
	}
	getWaitsJSON(t, good, token, http.StatusOK, &body)
	if len(body.Waits) != 1 {
		t.Fatalf("waits = %v, want the ended one", body.Waits)
	}
	got := body.Waits[0]
	want := map[string]any{"conversation_id": "c1", "kind": "awaiting", "close_reason": "answered", "workspace_id": "ws-waits", "task_id": "t1",
		"opened_at": opened.Format(time.RFC3339Nano), "closed_at": closed.Format(time.RFC3339Nano), "id": got["id"]}
	if len(got) != len(want) || got["id"] == "" {
		t.Errorf("wait = %v, want the fields of %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("wait[%s] = %v, want %v", k, got[k], v)
		}
	}
	if body.RecordedSince.IsZero() || body.RecordedSince.After(opened) {
		t.Errorf("recorded_since = %v, want when the store was made", body.RecordedSince)
	}

	// None is an empty list, not null.
	var empty map[string]json.RawMessage
	getWaitsJSON(t, waitsURL(srv.URL, "2020-01-01T00:00:00Z", "2020-01-02T00:00:00+02:00"), token, http.StatusOK, &empty)
	if string(empty["waits"]) != "[]" {
		t.Errorf("waits = %s, want []", empty["waits"])
	}

	getWaitsJSON(t, waitsURL(srv.URL, "2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z"), token, http.StatusOK, nil) // 31 days
	for name, u := range map[string]string{
		"no range":          srv.URL + "/api/v1/waits",
		"no to":             srv.URL + "/api/v1/waits?from=2026-12-01T00:00:00Z",
		"not a time":        waitsURL(srv.URL, "yesterday", "2026-12-01T00:00:00Z"),
		"empty range":       waitsURL(srv.URL, "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z"),
		"backwards":         waitsURL(srv.URL, "2026-12-02T00:00:00Z", "2026-12-01T00:00:00Z"),
		"more than 31 days": waitsURL(srv.URL, "2026-12-01T00:00:00Z", "2027-01-01T00:00:01Z"),
	} {
		t.Run(name, func(t *testing.T) { getWaitsJSON(t, u, token, http.StatusBadRequest, nil) })
	}
}

// LOOM-322: a waiting task and its conversation's list row say when the
// wait began, which one prompt replacing another doesn't move; nothing
// else carries it.
func TestWaitingSince(t *testing.T) {
	srv, _, store := newTestServerWith(t, func(s registry.Store) []api.Option { return []api.Option{api.WithWaits(s)} })
	token, _ := login(t, srv.URL, testPassword)
	seedWaitTask(t, store, "t0", "c1")
	moveTask(t, store, "t0", registry.TaskStatusAwaitingInput) // superseded next
	seedWaitTask(t, store, "t1", "c1")

	read := func() (row map[string]any, tasks map[string]map[string]any) {
		t.Helper()
		var list struct {
			Conversations []map[string]any `json:"conversations"`
		}
		getWaitsJSON(t, srv.URL+"/api/v1/conversations", token, http.StatusOK, &list)
		var detail struct {
			Tasks []map[string]any `json:"tasks"`
		}
		getWaitsJSON(t, srv.URL+"/api/v1/conversations/c1", token, http.StatusOK, &detail)
		tasks = map[string]map[string]any{}
		for _, task := range detail.Tasks {
			tasks[task["id"].(string)] = task
		}
		return list.Conversations[0], tasks
	}
	check := func(when string, since any) {
		t.Helper()
		row, tasks := read()
		if row["waiting_since"] != since || tasks["t1"]["waiting_since"] != since {
			t.Errorf("%s: waiting_since = %v on the row, %v on the task, want %v", when, row["waiting_since"], tasks["t1"]["waiting_since"], since)
		}
		if got, ok := tasks["t0"]["waiting_since"]; ok {
			t.Errorf("%s: the superseded task has waiting_since %v", when, got)
		}
	}
	check("running", nil)
	first := moveTask(t, store, "t1", registry.TaskStatusNeedsAttention).Format(time.RFC3339Nano)
	check("at a prompt", first)
	replaced := moveTask(t, store, "t1", registry.TaskStatusNeedsAttention).Format(time.RFC3339Nano)
	check("prompt replaced", first)
	if row, _ := read(); row["updated_at"] != replaced {
		t.Errorf("updated_at = %v, want the replacement's %v", row["updated_at"], replaced)
	}
	moveTask(t, store, "t1", registry.TaskStatusHumanTakeover)
	check("taken over", nil)
}

// LOOM-322: a server without the record says so, and still lists
// conversations.
func TestWaits_NotConfigured(t *testing.T) {
	srv, _, store := newTestServerWith(t, func(registry.Store) []api.Option { return nil })
	token, _ := login(t, srv.URL, testPassword)
	seedWaitTask(t, store, "t1", "c1")
	moveTask(t, store, "t1", registry.TaskStatusAwaitingInput)
	getWaitsJSON(t, waitsURL(srv.URL, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"), token, http.StatusNotImplemented, nil)
	var list struct {
		Conversations []map[string]any `json:"conversations"`
	}
	getWaitsJSON(t, srv.URL+"/api/v1/conversations", token, http.StatusOK, &list)
	if _, ok := list.Conversations[0]["waiting_since"]; ok {
		t.Error("waiting_since on a server without the record")
	}
}

// failingWaits is a WaitStore whose reads fail.
type failingWaits struct{}

func (failingWaits) ListWaits(context.Context, time.Time, time.Time) ([]*registry.Wait, time.Time, error) {
	return nil, time.Time{}, errors.New("database is locked")
}

func (failingWaits) ListOpenTaskWaits(context.Context) ([]*registry.Wait, error) {
	return nil, errors.New("database is locked")
}

func TestWaits_StoreFails(t *testing.T) {
	srv, _, store := newTestServerWith(t, func(registry.Store) []api.Option { return []api.Option{api.WithWaits(failingWaits{})} })
	token, _ := login(t, srv.URL, testPassword)
	seedWaitTask(t, store, "t1", "c1")
	for _, u := range []string{waitsURL(srv.URL, "2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"),
		srv.URL + "/api/v1/conversations", srv.URL + "/api/v1/conversations/c1"} {
		getWaitsJSON(t, u, token, http.StatusInternalServerError, nil)
	}
}
