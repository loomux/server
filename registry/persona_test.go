package registry_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Loomux/server/registry"
)

// LOOM-350: a persona name is one argv element after a fixed flag, and a
// file name Codex reads (<name>.config.toml): no flag, path, shell
// metacharacter or whitespace.
func TestValidatePersona(t *testing.T) {
	for name, ok := range map[string]bool{
		"reviewer": true, "code-reviewer": true, "review_v2": true, "gpt5.review": true, "R2": true,
		strings.Repeat("a", 64): true,

		"": false, strings.Repeat("a", 65): false, "-p": false, "--agent": false, ".hidden": false, "_x": false,
		"a..b": false, "../x": false, "a/b": false, "a b": false, "a;b": false, "a|b": false, "$(id)": false,
		"`id`": false, "a\n": false, "a'": false, `a"`: false, "a=b": false, "a*": false, "a\\b": false, "rëview": false,
	} {
		if err := registry.ValidatePersona(name); (err == nil) != ok {
			t.Errorf("ValidatePersona(%q) = %v, want ok=%v", name, err, ok)
		}
	}
}

func TestTargetValidate_Personas(t *testing.T) {
	many := make([]string, registry.MaxPersonasPerAgentType+1)
	for i := range many {
		many[i] = fmt.Sprintf("p%d", i)
	}
	for _, tc := range []struct {
		name     string
		personas map[string][]string
		wantErr  string
	}{
		{name: "none", personas: nil},
		{name: "empty map", personas: map[string][]string{}},
		{name: "lists", personas: map[string][]string{"claude-code": {"reviewer", "builder"}, "codex": {"review"}}},
		{name: "blank agent type", personas: map[string][]string{" ": {"reviewer"}}, wantErr: "blank or padded"},
		{name: "padded agent type", personas: map[string][]string{"codex ": {"reviewer"}}, wantErr: "blank or padded"},
		{name: "empty list", personas: map[string][]string{"codex": {}}, wantErr: `personas["codex"]: list at least one`},
		{name: "bad name", personas: map[string][]string{"codex": {"../x"}}, wantErr: registry.PersonaRule},
		{name: "duplicate", personas: map[string][]string{"codex": {"a", "a"}}, wantErr: `"a" is listed twice`},
		{name: "too many", personas: map[string][]string{"codex": many}, wantErr: "at most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &registry.Target{ID: "t", Name: "t", Kind: registry.TargetKindLocal, Personas: tc.personas}
			err := target.Validate()
			if tc.wantErr == "" && err != nil {
				t.Fatalf("Validate = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("Validate = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestTargetAllowsPersona(t *testing.T) {
	target := &registry.Target{Personas: map[string][]string{"claude-code": {"reviewer"}}}
	for _, tc := range []struct {
		agentType, persona string
		want               bool
	}{
		{"claude-code", "reviewer", true},
		{"claude-code", "", true},
		{"codex", "", true},
		{"claude-code", "builder", false},
		{"codex", "reviewer", false},
	} {
		if got := target.AllowsPersona(tc.agentType, tc.persona); got != tc.want {
			t.Errorf("AllowsPersona(%q, %q) = %v, want %v", tc.agentType, tc.persona, got, tc.want)
		}
	}
}
