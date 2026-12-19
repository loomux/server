package app

import (
	"slices"
	"testing"
)

// LOOM-301: opencode is opt-in. The defaults don't change; naming it in
// LOOMUX_AGENT_TYPES registers it; an unknown name fails startup.
func TestDefaultAgentTypes_NoOpenCode(t *testing.T) {
	if _, ok := DefaultAgentTypes()["opencode"]; ok {
		t.Error("opencode is registered by default; it must be opt-in")
	}
	if _, ok := OptionalAgentTypes()["opencode"]; !ok {
		t.Error("opencode isn't an optional agent type")
	}
}

func TestParseAgentTypes(t *testing.T) {
	for raw, want := range map[string][]string{
		"":                      nil,
		" , ":                   nil,
		"opencode":              {"opencode"},
		" opencode , opencode ": {"opencode"},
	} {
		got, err := parseAgentTypes(raw)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("parseAgentTypes(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"gemini", "opencode,claude-code", "OpenCode"} {
		if _, err := parseAgentTypes(raw); err == nil {
			t.Errorf("parseAgentTypes(%q): want an error", raw)
		}
	}
}

func TestLoadConfig_AgentTypesFromEnv(t *testing.T) {
	setRouterEnv(t)
	t.Setenv(envAgentTypes, "opencode")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !slices.Equal(cfg.AgentTypes, []string{"opencode"}) {
		t.Errorf("AgentTypes = %q", cfg.AgentTypes)
	}
	t.Setenv(envAgentTypes, "nope")
	if _, err := LoadConfig(); err == nil {
		t.Error("LoadConfig with an unknown agent type: want an error")
	}
}

func TestAddOptionalAgentTypes(t *testing.T) {
	reg := DefaultAgentTypes()
	if err := addOptionalAgentTypes(reg, nil); err != nil || len(reg) != len(DefaultAgentTypes()) {
		t.Fatalf("no names: %v, %d entries", err, len(reg))
	}
	if err := addOptionalAgentTypes(reg, []string{"opencode"}); err != nil {
		t.Fatal(err)
	}
	if at, ok := reg["opencode"]; !ok || at.Binary != "opencode" {
		t.Errorf("opencode not registered: %+v", at)
	}
	if names := dispatchableAgentTypeNames(reg); !slices.Contains(names, "opencode") {
		t.Errorf("dispatchable = %q, want opencode offered to the router", names)
	}
	if _, ok := agentDescriptionsFor(reg)["opencode"]; !ok {
		t.Error("opencode has no description for the routing prompt")
	}
	// Its profile can be overridden like the others' once it's there.
	if err := reg.ApplyProfileOverrides(nil); err != nil {
		t.Fatal(err)
	}
	if err := addOptionalAgentTypes(reg, []string{"gemini"}); err == nil {
		t.Error("unknown name: want an error")
	}
}
