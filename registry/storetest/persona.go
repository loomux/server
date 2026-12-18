package storetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/Loomux/server/registry"
)

// LOOM-350: a target's persona allow-lists round-trip through create,
// update and list; a target that never set one allows none.
func testTargetPersonas(t *testing.T, s registry.Store) {
	ctx := context.Background()
	target := createTestTarget(t, s)
	got, err := s.GetTarget(ctx, target.ID)
	if err != nil {
		t.Fatalf("GetTarget: %v", err)
	}
	if len(got.Personas) != 0 {
		t.Fatalf("new target's personas = %+v, want none", got.Personas)
	}

	want := map[string][]string{"claude-code": {"reviewer", "builder"}, "codex": {"review"}}
	got.Personas = want
	if err := s.UpdateTarget(ctx, got); err != nil {
		t.Fatalf("UpdateTarget: %v", err)
	}
	if got, err := s.GetTarget(ctx, target.ID); err != nil || !reflect.DeepEqual(got.Personas, want) {
		t.Fatalf("GetTarget.Personas = %+v, %v; want %+v", got.Personas, err, want)
	}
	created := &registry.Target{ID: "with-personas", Name: "with-personas", Kind: registry.TargetKindLocal,
		Personas: map[string][]string{"codex": {"review"}}}
	if err := s.CreateTarget(ctx, created); err != nil {
		t.Fatalf("CreateTarget: %v", err)
	}
	list, err := s.ListTargets(ctx)
	if err != nil {
		t.Fatalf("ListTargets: %v", err)
	}
	byID := map[string]*registry.Target{}
	for _, tg := range list {
		byID[tg.ID] = tg
	}
	if !reflect.DeepEqual(byID[created.ID].Personas, created.Personas) {
		t.Fatalf("created target's personas = %+v, want %+v", byID[created.ID].Personas, created.Personas)
	}

	got.Personas = nil
	if err := s.UpdateTarget(ctx, got); err != nil {
		t.Fatalf("UpdateTarget(clear): %v", err)
	}
	if cleared, err := s.GetTarget(ctx, target.ID); err != nil || len(cleared.Personas) != 0 {
		t.Fatalf("cleared personas = %+v, %v; want none", cleared.Personas, err)
	}
}

// LOOM-350: a task records the persona it was launched as; later updates
// keep it, whatever the struct passed holds.
func testTaskPersona(t *testing.T, s registry.Store) {
	ctx := context.Background()
	ws := createTestWorkspace(t, s)
	task := &registry.Task{ID: "persona-task", WorkspaceID: ws.ID, Kind: registry.TaskKindAgent, AgentType: "claude-code",
		TmuxSession: "loomux-persona", Status: registry.TaskStatusRunning, ConversationID: "conv-1", Persona: "reviewer"}
	if err := s.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	got, err := s.GetTask(ctx, task.ID)
	if err != nil || got.Persona != "reviewer" {
		t.Fatalf("GetTask.Persona = %q, %v; want reviewer", got.Persona, err)
	}
	got.Status = registry.TaskStatusCompleted
	got.Persona = "other"
	if err := s.UpdateTask(ctx, got); err != nil {
		t.Fatalf("UpdateTask: %v", err)
	}
	tasks, err := s.ListTasksByWorkspace(ctx, ws.ID)
	if err != nil || len(tasks) != 1 || tasks[0].Persona != "reviewer" {
		t.Fatalf("ListTasks = %+v, %v; want one task with persona reviewer", tasks, err)
	}
}

// LOOM-350: a dispatch keeps the persona it asked for, so a queued job
// runs from its row alone.
func testDispatchPersona(t *testing.T, s registry.Store) {
	ctx := context.Background()
	d := &registry.Dispatch{ID: "persona-dispatch", ConversationID: "conv-persona", Message: "review",
		RequestHash: "h", Persona: "reviewer"}
	if err := s.CreateDispatch(ctx, d, nil); err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}
	got, err := s.GetDispatch(ctx, d.ID)
	if err != nil || got.Persona != "reviewer" {
		t.Fatalf("GetDispatch.Persona = %q, %v; want reviewer", got.Persona, err)
	}
	plain := &registry.Dispatch{ID: "plain-dispatch", ConversationID: "conv-plain", Message: "hi", RequestHash: "h2"}
	if err := s.CreateDispatch(ctx, plain, nil); err != nil {
		t.Fatalf("CreateDispatch(plain): %v", err)
	}
	if got, err := s.GetDispatch(ctx, plain.ID); err != nil || got.Persona != "" {
		t.Fatalf("plain dispatch's persona = %q, %v; want none", got.Persona, err)
	}
}

// LOOM-351: a one-shot task has no session and keeps its output, set as
// it ends.
func testTaskOneShot(t *testing.T, s registry.Store) {
	ctx := context.Background()
	ws := createTestWorkspace(t, s)
	task := &registry.Task{ID: "one-shot-task", WorkspaceID: ws.ID, Kind: registry.TaskKindOneShot, AgentType: "codex",
		Status: registry.TaskStatusRunning, ConversationID: "conv-1"}
	if err := s.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	got, err := s.GetTask(ctx, task.ID)
	if err != nil || got.Kind != registry.TaskKindOneShot || got.TmuxSession != "" || got.Output != "" {
		t.Fatalf("GetTask = %+v, %v", got, err)
	}
	got.Status = registry.TaskStatusCompleted
	got.Output = "LGTM"
	if ok, err := s.TransitionTask(ctx, got, registry.TaskStatusRunning); err != nil || !ok {
		t.Fatalf("TransitionTask = %v, %v", ok, err)
	}
	tasks, err := s.ListTasksByWorkspace(ctx, ws.ID)
	if err != nil || len(tasks) != 1 || tasks[0].Output != "LGTM" || tasks[0].Status != registry.TaskStatusCompleted {
		t.Fatalf("ListTasks = %+v, %v; want the output kept", tasks, err)
	}
	d := &registry.Dispatch{ID: "one-shot-dispatch", ConversationID: "conv-1", Message: "review", RequestHash: "h", OneShot: true}
	if err := s.CreateDispatch(ctx, d, nil); err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}
	if got, err := s.GetDispatch(ctx, d.ID); err != nil || !got.OneShot {
		t.Fatalf("GetDispatch.OneShot = %+v, %v", got, err)
	}
}
