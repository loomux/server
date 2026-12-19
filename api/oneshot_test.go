package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Loomux/server/registry"
)

// LOOM-351: a dispatch may ask for a one-shot run; it is kept on the job
// and shown on it, and left out when not asked for.
func TestDispatch_OneShot(t *testing.T) {
	srv, _, store := newTestServer(t)
	token, _ := login(t, srv.URL, testPassword)

	status, body := doJSON(t, http.MethodPost, srv.URL+"/api/v1/dispatch", token, map[string]any{
		"conversation_id": "c1", "message": "review the diff", "one_shot": true,
	})
	if status != http.StatusAccepted || !strings.Contains(body, `"one_shot":true`) {
		t.Fatalf("POST = %d %s, want 202 showing one_shot", status, body)
	}
	var d struct {
		DispatchID string `json:"dispatch_id"`
	}
	_ = json.Unmarshal([]byte(body), &d)
	stored, err := store.GetDispatch(context.Background(), d.DispatchID)
	if err != nil || !stored.OneShot {
		t.Errorf("stored dispatch = %+v, %v; want one_shot", stored, err)
	}
	if status, body := doJSON(t, http.MethodGet, srv.URL+"/api/v1/dispatches/"+d.DispatchID, token, nil); status != http.StatusOK ||
		!strings.Contains(body, `"one_shot":true`) {
		t.Errorf("GET = %d %s, want one_shot", status, body)
	}

	status, body = doJSON(t, http.MethodPost, srv.URL+"/api/v1/dispatch", token, map[string]any{"conversation_id": "c2", "message": "hi"})
	if status != http.StatusAccepted || strings.Contains(body, "one_shot") {
		t.Errorf("POST without one_shot = %d %s, want 202 with no one_shot field", status, body)
	}
	status, body = doJSON(t, http.MethodPost, srv.URL+"/api/v1/dispatch", token, map[string]any{
		"conversation_id": "c3", "message": "hi", "one_shot": "yes",
	})
	if status != http.StatusBadRequest {
		t.Errorf("POST with a string one_shot = %d %s, want 400", status, body)
	}
}

// A one-shot has no pane: attach-info and takeover, drive or watch, are
// 409 no_pane, and no hold is left. Its output is on the conversation's
// task.
func TestOneShot_NoPane(t *testing.T) {
	h := newHoldServer(t)
	ctx := context.Background()
	for id, status := range map[string]registry.TaskStatus{"running": registry.TaskStatusRunning, "done": registry.TaskStatusCompleted} {
		task := &registry.Task{ID: id, WorkspaceID: h.ws.ID, Kind: registry.TaskKindOneShot, AgentType: "codex",
			Status: status, ConversationID: "conv-1", Output: "LGTM from " + id}
		if err := h.store.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	status, body := doJSON(t, http.MethodGet, h.base+"/api/v1/tasks/running/attach-info", h.tokenA, nil)
	if status != http.StatusConflict || !strings.Contains(body, `"code":"no_pane"`) {
		t.Errorf("attach-info = %d %s, want 409 no_pane", status, body)
	}
	for _, mode := range []string{"drive", "watch"} {
		status, out := h.post("running/takeover", h.tokenA, map[string]any{"mode": mode})
		if status != http.StatusConflict || out.Code != "no_pane" || out.Hold != nil {
			t.Errorf("%s takeover = %d %+v, want 409 no_pane", mode, status, out)
		}
	}
	if holds, _ := h.store.ListActiveTaskHolds(ctx); len(holds) != 0 {
		t.Errorf("holds = %d, want none", len(holds))
	}
	if len(h.exec.detached) != 0 {
		t.Errorf("the target was asked to detach clients of %q", h.exec.detached)
	}
	status, body = doJSON(t, http.MethodGet, h.base+"/api/v1/conversations/conv-1", h.tokenA, nil)
	if status != http.StatusOK || !strings.Contains(body, `"output":"LGTM from done"`) || !strings.Contains(body, `"kind":"one_shot"`) {
		t.Errorf("conversation = %d %s, want the one-shot tasks with their output", status, body)
	}
}
