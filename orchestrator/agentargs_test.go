package orchestrator_test

import (
	"context"
	"testing"

	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
)

// LOOM-307: an agent task records the model and effort it was launched
// with, from its creation on; a command task never carries any.
func TestLaunchWithID_RecordsAgentArgs(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	pin := registry.AgentArgs{Model: "opus", Effort: "high"}

	task, err := o.LaunchWithID(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "pinned", "claude",
		orchestrator.WithAgentArgs(pin))
	if err != nil {
		t.Fatalf("LaunchWithID: %v", err)
	}
	if task.AgentArgs != pin {
		t.Errorf("task.AgentArgs = %+v, want %+v", task.AgentArgs, pin)
	}
	if stored, err := store.GetTask(ctx, "pinned"); err != nil || stored.AgentArgs != pin {
		t.Errorf("stored task = %+v, %v; want AgentArgs %+v", stored, err, pin)
	}

	cmd, err := o.LaunchWithID(ctx, ws.ID, "conv-1", registry.TaskKindCommand, "", "cmd", "true",
		orchestrator.WithAgentArgs(pin))
	if err != nil {
		t.Fatalf("LaunchWithID(command): %v", err)
	}
	if !cmd.AgentArgs.IsZero() {
		t.Errorf("command task.AgentArgs = %+v, want zero", cmd.AgentArgs)
	}
}

// LOOM-350: an agent task records the persona it was launched as, from
// its creation on; a command task never carries one.
func TestLaunchWithID_RecordsPersona(t *testing.T) {
	store, ws, _, _, o := setup(t)
	ctx := context.Background()
	task, err := o.LaunchWithID(ctx, ws.ID, "conv-1", registry.TaskKindAgent, "claude-code", "as-reviewer", "claude",
		orchestrator.WithPersona("reviewer"))
	if err != nil {
		t.Fatalf("LaunchWithID: %v", err)
	}
	if task.Persona != "reviewer" {
		t.Errorf("task.Persona = %q, want reviewer", task.Persona)
	}
	if stored, err := store.GetTask(ctx, "as-reviewer"); err != nil || stored.Persona != "reviewer" {
		t.Errorf("stored task = %+v, %v; want persona reviewer", stored, err)
	}
	cmd, err := o.LaunchWithID(ctx, ws.ID, "conv-1", registry.TaskKindCommand, "", "cmd-persona", "true",
		orchestrator.WithPersona("reviewer"))
	if err != nil {
		t.Fatalf("LaunchWithID(command): %v", err)
	}
	if cmd.Persona != "" {
		t.Errorf("command task.Persona = %q, want none", cmd.Persona)
	}
}
