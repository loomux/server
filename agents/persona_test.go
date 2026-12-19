package agents_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Loomux/server/agents"
	"github.com/Loomux/server/credentials"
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

// The Codex check, run as the router runs it (the agent's env file loaded
// first), follows a CODEX_HOME the vault sets, not the account's default:
// a profile only in ~/.codex is missing for an agent started with another
// CODEX_HOME (review of #607).
func TestCodexPersonaCheck_InTheAgentsEnvironment(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	home := t.TempDir()
	codexHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "reviewer.config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := credentials.NewEnvFile("task-1", map[string]string{"CODEX_HOME": codexHome})
	if err != nil {
		t.Fatal(err)
	}
	run := func(script string) error {
		cmd := exec.Command(sh)
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		return cmd.Run()
	}
	if err := run(env.Write); err != nil {
		t.Fatalf("writing the env file: %v", err)
	}
	check := agents.Codex().Persona.Check("reviewer")
	if err := run("( " + check + " )"); err != nil {
		t.Fatalf("without the env file the default home has it: %v", err)
	}
	if err := run("( " + env.Load + check + " )"); err == nil {
		t.Error("check passed in an environment whose CODEX_HOME lacks the profile")
	}
	if _, err := os.Stat(filepath.Join(home, ".loomux", "env", "task-1")); err != nil {
		t.Errorf("Load removed the env file: %v", err)
	}
}

// LOOM-351: both adapters run headless — claude -p, codex exec — with the
// pane's permission modes mapped onto the headless form's own flags.
func TestAdapters_OneShot(t *testing.T) {
	cc, cx := agents.ClaudeCode(), agents.Codex()
	if cc.OneShot == nil || !slices.Equal(cc.OneShot.Args, []string{"-p", "--output-format", "text"}) {
		t.Errorf("claude-code one-shot = %+v", cc.OneShot)
	}
	if got := cc.OneShot.PermissionModes["manual"]; !slices.Equal(got, []string{"--permission-mode", "manual"}) {
		t.Errorf("claude-code manual = %q", got)
	}
	if cx.OneShot == nil || !slices.Equal(cx.OneShot.Args, []string{"exec", "--skip-git-repo-check", "--color", "never"}) ||
		!slices.Equal(cx.OneShot.StdinArgs, []string{"-"}) || len(cc.OneShot.StdinArgs) != 0 {
		t.Errorf("one-shot = claude %+v, codex %+v; want codex to read its prompt from stdin with -", cc.OneShot, cx.OneShot)
	}
	for mode, want := range map[string]string{"manual": "read-only", "auto": "workspace-write", "accept-edits": "workspace-write"} {
		if got := cx.OneShot.PermissionModes[mode]; !slices.Equal(got, []string{"--sandbox", want}) {
			t.Errorf("codex %s = %q, want --sandbox %s", mode, got, want)
		}
	}
}
