package agents_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Loomux/server/agents"
	"github.com/Loomux/server/router"
)

// LOOM-350: Claude Code takes a persona as --agent, Codex as --profile;
// only Codex, which starts on its defaults when the profile is missing,
// needs it checked on the target first.
func TestAdapters_Persona(t *testing.T) {
	cc, cx := agents.ClaudeCode(), agents.Codex()
	if cc.Persona == nil || !slices.Equal(cc.Persona.Args("reviewer"), []string{"--agent", "reviewer"}) {
		t.Errorf("claude-code persona = %+v, want --agent reviewer", cc.Persona)
	}
	if cc.Persona.Check != nil {
		t.Error("claude-code checks its persona; it refuses an unknown --agent itself")
	}
	if cx.Persona == nil || !slices.Equal(cx.Persona.Args("reviewer"), []string{"--profile", "reviewer"}) {
		t.Errorf("codex persona = %+v, want --profile reviewer", cx.Persona)
	}
	if cx.Persona.Check == nil {
		t.Fatal("codex has no persona check; it starts without a missing profile")
	}
	reg := router.AgentTypeRegistry{"claude-code": cc, "codex": cx}
	for _, name := range []string{"claude-code", "codex"} {
		if err := reg.CheckPersona(name); err != nil {
			t.Errorf("CheckPersona(%s) = %v", name, err)
		}
	}
}

// The Codex check passes only when $CODEX_HOME/<name>.config.toml (or
// ~/.codex's, with CODEX_HOME unset) is a file.
func TestCodexPersonaCheck(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	check := agents.Codex().Persona.Check
	home := t.TempDir()
	codexHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "reviewer.config.toml"), []byte("model = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "builder.config.toml"), []byte("model = \"x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".codex", "dir.config.toml"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(name string, env ...string) bool {
		cmd := exec.Command(sh, "-c", check(name))
		cmd.Env = append([]string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}, env...)
		return cmd.Run() == nil
	}
	for _, tc := range []struct {
		name string
		env  []string
		want bool
	}{
		{"reviewer", nil, true},
		{"builder", nil, false},
		{"dir", nil, false},
		{"builder", []string{"CODEX_HOME=" + codexHome}, true},
		{"reviewer", []string{"CODEX_HOME=" + codexHome}, false},
	} {
		if got := run(tc.name, tc.env...); got != tc.want {
			t.Errorf("check(%q) with %v = %v, want %v (%s)", tc.name, tc.env, got, tc.want, check(tc.name))
		}
	}
}
