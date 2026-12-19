package agents_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Loomux/server/agents"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

// TestOpenCode_LiveTUI drives a real, signed-in opencode TUI in a private
// tmux server through the adapter's own launch setup (LOOM-301): the
// first turn from --prompt, a second turn typed into the pane, a
// permission prompt read off the pane and rejected, a turn interrupted,
// and one that runs a subagent. Each turn's end must
// come from the plugin's marker. It spends a few cheap model calls, so
// it runs only with LOOMUX_TEST_OPENCODE=1; LOOMUX_TEST_OPENCODE_MODEL
// (provider/model) picks the model, else opencode's own default.
func TestOpenCode_LiveTUI(t *testing.T) {
	if os.Getenv("LOOMUX_TEST_OPENCODE") != "1" {
		t.Skip("set LOOMUX_TEST_OPENCODE=1 to run a real opencode (spends model calls)")
	}
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatal("opencode not installed")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatal("tmux not installed")
	}
	base, err := os.MkdirTemp("", "lxoc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	ws := filepath.Join(base, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	// The project's own opencode config: the permission rule that makes a
	// shell command ask, and the model. (OPENCODE_CONFIG would replace
	// the user's global config, providers and all.)
	projectCfg := map[string]any{"permission": map[string]any{"bash": "ask"}}
	if m := os.Getenv("LOOMUX_TEST_OPENCODE_MODEL"); m != "" {
		projectCfg["model"] = m
	}
	b, _ := json.Marshal(projectCfg)
	if err := os.WriteFile(filepath.Join(ws, "opencode.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "info", "exclude"), []byte("opencode.json\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	socket := "lxoc-" + fmt.Sprint(os.Getpid())
	tmux := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v %s", args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() })

	at := agents.OpenCode()
	marker := filepath.Join(base, "markers", "task.done")
	launch := "sh -c " + router.ShellQuote(at.LaunchSetup) + " loomux-launch " + router.ShellQuote(bin) +
		" --standalone " + router.ShellQuote("--prompt=Reply with exactly the word PONG and nothing else.")
	env := "LOOMUX_MARKER_PATH=" + router.ShellQuote(marker) + " "
	// A pane that exits stays, to show why.
	tmux("new-session", "-d", "-s", "keep", "sleep 3600")
	tmux("set-option", "-g", "remain-on-exit", "on")
	// As targets.NewSession does: sh, whatever the default-shell.
	tmux("new-session", "-d", "-s", "oc", "-x", "160", "-y", "45", "-c", ws, "sh", "-c", env+launch)

	pane := func() string { return tmux("capture-pane", "-p", "-J", "-S", "-", "-t", "oc") }
	waitTurn := func(what string) map[string]string {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for !fileExists(marker) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: no marker after 3 minutes; pane:\n%s", what, pane())
			}
			time.Sleep(500 * time.Millisecond)
		}
		var reply map[string]string
		b, err := os.ReadFile(marker + ".reply")
		if err != nil || json.Unmarshal(b, &reply) != nil {
			t.Fatalf("%s: payload %q (%v)", what, b, err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(marker + ".reply")
		t.Logf("%s: %+v", what, reply)
		return reply
	}

	// Turn 1: the first message from --prompt.
	if r := waitTurn("turn 1"); r["outcome"] != "succeeded" || !strings.Contains(r["last_assistant_message"], "PONG") {
		t.Errorf("turn 1 payload = %+v, want PONG, succeeded", r)
	}
	if a := agents.DetectOpenCodePrompt(pane()); a != nil {
		t.Errorf("idle pane read as a prompt: %+v", a)
	}

	// Turn 2: typed into the pane, as Loomux sends later turns.
	tmux("send-keys", "-t", "oc", "-l", "Reply with exactly the word SECOND.")
	time.Sleep(300 * time.Millisecond)
	tmux("send-keys", "-t", "oc", "Enter")
	if r := waitTurn("turn 2"); !strings.Contains(r["last_assistant_message"], "SECOND") {
		t.Errorf("turn 2 payload = %+v, want SECOND", r)
	}

	// Turn 3: a shell command, which the user's rule makes ask. No marker
	// while it waits; the prompt is read off the pane; rejecting it ends
	// the turn (interrupted).
	tmux("send-keys", "-t", "oc", "-l", "Run the shell command: echo loomux-live-check")
	time.Sleep(300 * time.Millisecond)
	tmux("send-keys", "-t", "oc", "Enter")
	var a *registry.Attention
	for deadline := time.Now().Add(3 * time.Minute); a == nil; time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("no permission prompt read after 3 minutes; pane:\n%s", pane())
		}
		if fileExists(marker) {
			t.Fatalf("marker written while the turn should be asking; pane:\n%s", pane())
		}
		a = agents.DetectOpenCodePrompt(pane())
	}
	if a.Kind != registry.AttentionPermission || !strings.Contains(a.Detail, "echo loomux-live-check") {
		t.Errorf("prompt = %+v, want the shell permission", a)
	}
	prev, next := at.OptionKeys(a)
	if prev != "Left" {
		t.Errorf("keys %s/%s", prev, next)
	}
	tmux("send-keys", "-t", "oc", next)
	time.Sleep(300 * time.Millisecond)
	tmux("send-keys", "-t", "oc", next)
	time.Sleep(300 * time.Millisecond)
	tmux("send-keys", "-t", "oc", "Enter")
	if r := waitTurn("turn 3 rejected"); r["outcome"] != "interrupted" {
		t.Errorf("turn 3 payload = %+v, want interrupted", r)
	}

	// Turn 4: a long one, interrupted with the adapter's InterruptKeys as
	// Loomux does when a turn times out.
	tmux("send-keys", "-t", "oc", "-l", "Write a 3000-word essay about rivers, as plain text. No tools.")
	time.Sleep(300 * time.Millisecond)
	tmux("send-keys", "-t", "oc", "Enter")
	time.Sleep(4 * time.Second)
	if fileExists(marker) {
		t.Fatalf("turn 4 ended before it could be interrupted; pane:\n%s", pane())
	}
	for i, k := range at.InterruptKeys {
		if i > 0 {
			time.Sleep(300 * time.Millisecond) // router's interruptKeyGap
		}
		tmux("send-keys", "-t", "oc", k)
	}
	if r := waitTurn("turn 4 interrupted"); r["outcome"] != "interrupted" {
		t.Errorf("turn 4 payload = %+v, want interrupted", r)
	}

	// Turn 5: a subagent. Its own end must not end the turn: the marker
	// comes once, after the parent's final reply.
	tmux("send-keys", "-t", "oc", "-l", "Use the task tool to launch a general subagent that replies with the word CHILD. "+
		"When it has replied, answer with exactly: DONE")
	time.Sleep(300 * time.Millisecond)
	tmux("send-keys", "-t", "oc", "Enter")
	if r := waitTurn("turn 5 subagent"); r["outcome"] != "succeeded" || !strings.Contains(r["last_assistant_message"], "DONE") {
		t.Errorf("turn 5 payload = %+v, want the parent's DONE after the subagent", r)
	}
	time.Sleep(3 * time.Second)
	if fileExists(marker) {
		t.Errorf("a second marker after turn 5; pane:\n%s", pane())
	}

	// The plugin went beside the marker, nowhere in the workspace.
	if _, err := os.Stat(filepath.Join(base, "markers", "opencode-plugin", "server.js")); err != nil {
		t.Errorf("plugin: %v", err)
	}
	if out, _ := exec.Command("git", "-C", ws, "status", "--porcelain").Output(); len(out) != 0 {
		t.Errorf("workspace changed: %s", out)
	}
}
