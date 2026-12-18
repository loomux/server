package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Loomux/server/api"
	"github.com/Loomux/server/registry"
)

// fakePersonaCheck allows "reviewer" only; "broken" is a store failure.
func fakePersonaCheck(_ context.Context, persona string) error {
	switch persona {
	case "reviewer":
		return nil
	case "broken":
		return errors.New("database is locked")
	}
	return fmt.Errorf("%w: persona %q is not allowed on any target", registry.ErrPersonaNotAllowed, persona)
}

// fakePersonaAgentCheck stands in for router.AgentTypeRegistry.CheckPersona:
// claude-code and codex take personas, anything else doesn't exist.
func fakePersonaAgentCheck(agentType string) error {
	if agentType == "claude-code" || agentType == "codex" {
		return nil
	}
	return fmt.Errorf("unknown agent type %q", agentType)
}

func errorText(t *testing.T, body string) string {
	t.Helper()
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Error
}

// LOOM-350: a dispatch may name a persona some target allow-lists; it is
// kept on the job and shown on it.
func TestDispatch_Persona(t *testing.T) {
	srv, _, store := newTestServer(t, api.WithPersonaCheck(fakePersonaCheck))
	token, _ := login(t, srv.URL, testPassword)

	status, body := doJSON(t, http.MethodPost, srv.URL+"/api/v1/dispatch", token, map[string]any{
		"conversation_id": "c1", "message": "review it", "persona": "reviewer",
	})
	if status != http.StatusAccepted || !strings.Contains(body, `"persona":"reviewer"`) {
		t.Fatalf("POST = %d %s, want 202 showing the persona", status, body)
	}
	var d struct {
		DispatchID string `json:"dispatch_id"`
	}
	_ = json.Unmarshal([]byte(body), &d)
	stored, err := store.GetDispatch(context.Background(), d.DispatchID)
	if err != nil || stored.Persona != "reviewer" {
		t.Errorf("stored dispatch = %+v, %v; want persona reviewer", stored, err)
	}
	if status, body := doJSON(t, http.MethodGet, srv.URL+"/api/v1/dispatches/"+d.DispatchID, token, nil); status != http.StatusOK ||
		!strings.Contains(body, `"persona":"reviewer"`) {
		t.Errorf("GET = %d %s, want the persona", status, body)
	}

	// None asked for: the field is left out.
	status, body = doJSON(t, http.MethodPost, srv.URL+"/api/v1/dispatch", token, map[string]any{"conversation_id": "c2", "message": "hi"})
	if status != http.StatusAccepted || strings.Contains(body, "persona") {
		t.Errorf("POST without persona = %d %s, want 202 with no persona field", status, body)
	}
}

// Fail closed: a persona no target allows, a malformed one, or any persona
// on a server with nothing to check it against is refused before a job
// exists; a failed check is the server's error, never a pass.
func TestDispatch_PersonaRefused(t *testing.T) {
	for _, tc := range []struct {
		name       string
		opts       []api.Option
		persona    string
		wantStatus int
		wantMsg    string
	}{
		{"not allowed", []api.Option{api.WithPersonaCheck(fakePersonaCheck)}, "builder", http.StatusBadRequest,
			`persona "builder" is not allowed on any target`},
		{"malformed", []api.Option{api.WithPersonaCheck(fakePersonaCheck)}, "--dangerously-skip-permissions", http.StatusBadRequest,
			"persona " + registry.PersonaRule},
		{"path", []api.Option{api.WithPersonaCheck(fakePersonaCheck)}, "../reviewer", http.StatusBadRequest, registry.PersonaRule},
		{"no check configured", nil, "reviewer", http.StatusBadRequest, "this server takes no persona"},
		{"check failed", []api.Option{api.WithPersonaCheck(fakePersonaCheck)}, "broken", http.StatusInternalServerError,
			"could not check persona"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, store := newTestServer(t, tc.opts...)
			token, _ := login(t, srv.URL, testPassword)
			status, body := doJSON(t, http.MethodPost, srv.URL+"/api/v1/dispatch", token, map[string]any{
				"conversation_id": "c1", "message": "review it", "persona": tc.persona,
			})
			if status != tc.wantStatus || !strings.Contains(errorText(t, body), tc.wantMsg) {
				t.Errorf("POST = %d %s, want %d with %q", status, body, tc.wantStatus, tc.wantMsg)
			}
			if ds, _ := store.ListDispatchesByConversation(context.Background(), "c1"); len(ds) != 0 {
				t.Errorf("dispatches stored: %+v, want none", ds)
			}
		})
	}
}

type personasTargetJSON struct {
	ID       string              `json:"id"`
	Personas map[string][]string `json:"personas"`
}

// LOOM-350: a target's persona allow-lists are set through the target
// API, shown on every read, and a PUT replaces the whole map only when it
// names personas.
func TestTargetPersonas_SetShowReplace(t *testing.T) {
	srv, _, store := newTestServer(t, api.WithPersonaAgentCheck(fakePersonaAgentCheck))
	token, _ := login(t, srv.URL, testPassword)
	ctx := context.Background()

	status, body := doJSON(t, http.MethodPost, srv.URL+"/api/v1/targets", token, map[string]any{
		"name": "workhost", "kind": "remote", "host": "workhost.example", "user": "u",
		"personas": map[string]any{"claude-code": []string{"reviewer", "builder"}},
	})
	if status != http.StatusCreated {
		t.Fatalf("POST = %d %s", status, body)
	}
	var created personasTargetJSON
	_ = json.Unmarshal([]byte(body), &created)
	want := map[string][]string{"claude-code": {"reviewer", "builder"}}
	if !reflect.DeepEqual(created.Personas, want) {
		t.Errorf("POST personas = %v, want %v", created.Personas, want)
	}
	if stored, _ := store.GetTarget(ctx, created.ID); !reflect.DeepEqual(stored.Personas, want) {
		t.Errorf("stored = %v", stored.Personas)
	}

	put := func(req map[string]any) personasTargetJSON {
		t.Helper()
		status, body := doJSON(t, http.MethodPut, srv.URL+"/api/v1/targets/"+created.ID, token, req)
		if status != http.StatusOK {
			t.Fatalf("PUT %v = %d %s", req, status, body)
		}
		var out personasTargetJSON
		_ = json.Unmarshal([]byte(body), &out)
		return out
	}
	if got := put(map[string]any{"permission_mode": "manual"}); !reflect.DeepEqual(got.Personas, want) {
		t.Errorf("PUT without personas: personas = %v, want them kept (%v)", got.Personas, want)
	}
	// Named: the whole map is replaced; an empty list allows none.
	got := put(map[string]any{"personas": map[string]any{"codex": []string{"review"}, "claude-code": []string{}}})
	want = map[string][]string{"codex": {"review"}}
	if !reflect.DeepEqual(got.Personas, want) {
		t.Errorf("PUT personas = %v, want %v", got.Personas, want)
	}
	if got := put(map[string]any{"personas": map[string]any{}}); len(got.Personas) != 0 || got.Personas == nil {
		t.Errorf("PUT personas {} = %v, want {} (none, and never null)", got.Personas)
	}
	status, body = doJSON(t, http.MethodGet, srv.URL+"/api/v1/targets/"+created.ID, token, nil)
	if status != http.StatusOK || !strings.Contains(body, `"personas":{}`) {
		t.Errorf("GET = %d %s, want personas {}", status, body)
	}
}

// Strict validation: only agent types that take a persona, only
// well-formed names; a plugin machine's request is checked the same way.
func TestTargetPersonas_Refused(t *testing.T) {
	srv, _, store := newTestServer(t, api.WithPersonaAgentCheck(fakePersonaAgentCheck))
	token, _ := login(t, srv.URL, testPassword)
	for _, tc := range []struct {
		name     string
		personas any
		plugin   bool
		wantMsg  string
	}{
		{"unknown agent type", map[string]any{"gemini": []string{"pro"}}, false, `personas["gemini"]: unknown agent type "gemini"`},
		{"flag", map[string]any{"codex": []string{"--yolo"}}, false, registry.PersonaRule},
		{"path", map[string]any{"codex": []string{"../../etc/x"}}, false, registry.PersonaRule},
		{"duplicate", map[string]any{"codex": []string{"a", "a"}}, false, "listed twice"},
		{"not a list", map[string]any{"codex": "reviewer"}, false, ""},
		{"plugin machine", map[string]any{"gemini": []string{"pro"}}, true, `personas["gemini"]: unknown agent type "gemini"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := map[string]any{"name": "box", "kind": "remote", "host": "box", "user": "u", "personas": tc.personas}
			if tc.plugin {
				req = map[string]any{"name": "box", "plugin": map[string]string{"id": "docker"}, "personas": tc.personas}
			}
			status, body := doJSON(t, http.MethodPost, srv.URL+"/api/v1/targets", token, req)
			if status != http.StatusBadRequest || !strings.Contains(errorText(t, body), tc.wantMsg) {
				t.Errorf("POST = %d %s, want 400 with %q", status, body, tc.wantMsg)
			}
		})
	}
	if targets, _ := store.ListTargets(context.Background()); len(targets) != 0 {
		t.Errorf("targets stored: %d, want none", len(targets))
	}
}

// attach-info says which persona the task was launched as.
func TestAttachInfo_Persona(t *testing.T) {
	srv, _, store := newTestServer(t)
	token, _ := login(t, srv.URL, testPassword)
	ctx := context.Background()
	if err := store.CreateTarget(ctx, &registry.Target{ID: "t1", Name: "workhost", Kind: registry.TargetKindRemote,
		Host: "workhost.example", User: "u"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateWorkspace(ctx, &registry.Workspace{ID: "w1", Name: "w1", Path: "/w", TargetID: "t1",
		Status: registry.WorkspaceStatusIdle}); err != nil {
		t.Fatal(err)
	}
	for id, persona := range map[string]string{"as-reviewer": "reviewer", "plain": ""} {
		if err := store.CreateTask(ctx, &registry.Task{ID: id, WorkspaceID: "w1", Kind: registry.TaskKindAgent, AgentType: "claude-code",
			TmuxSession: "loomux-" + id, Status: registry.TaskStatusAwaitingInput, Persona: persona}); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[string]string{"as-reviewer": `"persona":"reviewer"`, "plain": `"persona":""`} {
		status, body := doJSON(t, http.MethodGet, srv.URL+"/api/v1/tasks/"+id+"/attach-info", token, nil)
		if status != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("attach-info %s = %d %s, want %s", id, status, body, want)
		}
	}
}

// A retry with the same Idempotency-Key gets the job it already started,
// and one with a different body the documented 422, even after the
// persona has left every allow-list: the allow-list is checked only for
// a request not seen before (review of #607).
func TestDispatch_PersonaIdempotentAfterAllowListChange(t *testing.T) {
	allowed := true
	check := func(ctx context.Context, persona string) error {
		if allowed {
			return nil
		}
		return fmt.Errorf("%w: persona %q is not allowed on any target", registry.ErrPersonaNotAllowed, persona)
	}
	srv, _, _ := newTestServer(t, api.WithPersonaCheck(check))
	token, _ := login(t, srv.URL, testPassword)
	hdr := map[string]string{"Idempotency-Key": "persona-retry"}
	body := map[string]string{"conversation_id": "c1", "message": "review it", "persona": "reviewer"}

	r1, first := mustPostDispatch(t, srv.URL+"/api/v1/dispatch", token, body, hdr)
	if r1.StatusCode != http.StatusAccepted {
		t.Fatalf("first POST = %d", r1.StatusCode)
	}
	allowed = false
	r2, again := mustPostDispatch(t, srv.URL+"/api/v1/dispatch", token, body, hdr)
	if r2.StatusCode != http.StatusAccepted || again.DispatchID != first.DispatchID {
		t.Errorf("retry = %d %+v, want 202 with the first dispatch %s", r2.StatusCode, again, first.DispatchID)
	}
	other := map[string]string{"conversation_id": "c1", "message": "review something else", "persona": "reviewer"}
	if r3, _ := mustPostDispatch(t, srv.URL+"/api/v1/dispatch", token, other, hdr); r3.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("another body, same key = %d, want 422", r3.StatusCode)
	}
	// A new request is still checked.
	if r4, _ := mustPostDispatch(t, srv.URL+"/api/v1/dispatch", token,
		map[string]string{"conversation_id": "c2", "message": "review it", "persona": "reviewer"}, nil); r4.StatusCode != http.StatusBadRequest {
		t.Errorf("new request after the allow-list changed = %d, want 400", r4.StatusCode)
	}
}
