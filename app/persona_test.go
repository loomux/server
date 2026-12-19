package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/registry/sqlite"
)

// LOOM-350: the API takes a persona some target allow-lists for an agent
// type this server launches as a persona; the launch checks the target
// and agent type the turn runs on.
func TestCheckDispatchPersona(t *testing.T) {
	store, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	agentTypes := DefaultAgentTypes()
	a := &App{store: store, agentRegistry: agentTypes, agentTypes: dispatchableAgentTypeNames(agentTypes)}
	ctx := context.Background()
	for _, tg := range []*registry.Target{
		{ID: "a", Name: "a", Kind: registry.TargetKindLocal, Personas: map[string][]string{"claude-code": {"reviewer"}}},
		{ID: "b", Name: "b", Kind: registry.TargetKindLocal, Personas: map[string][]string{"codex": {"review"}, "gemini": {"stale"}}},
		{ID: "c", Name: "c", Kind: registry.TargetKindLocal},
	} {
		if err := store.CreateTarget(ctx, tg); err != nil {
			t.Fatal(err)
		}
	}
	for persona, ok := range map[string]bool{"reviewer": true, "review": true, "builder": false, "stale": false} {
		err := a.CheckDispatchPersona(ctx, persona)
		if (err == nil) != ok {
			t.Errorf("CheckDispatchPersona(%q) = %v, want ok=%v", persona, err, ok)
		}
		if err != nil && !errors.Is(err, registry.ErrPersonaNotAllowed) {
			t.Errorf("CheckDispatchPersona(%q) = %v, want ErrPersonaNotAllowed", persona, err)
		}
	}
	for agentType, ok := range map[string]bool{"claude-code": true, "codex": true, "gemini": false, "": false} {
		if err := a.CheckPersonaAgent(agentType); (err == nil) != ok {
			t.Errorf("CheckPersonaAgent(%q) = %v, want ok=%v", agentType, err, ok)
		}
	}
}
