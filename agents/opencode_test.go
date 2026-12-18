package agents_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Loomux/server/agents"
	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

// LOOM-301: the opencode adapter's declarations.
func TestOpenCode_Declares(t *testing.T) {
	at := agents.OpenCode()
	if at.Tier != completion.TierMarker || at.DetectPrompt == nil {
		t.Errorf("Tier = %v, DetectPrompt set = %v; want TierMarker with a prompt reader", at.Tier, at.DetectPrompt != nil)
	}
	if at.Binary != "opencode" || at.LaunchTemplate != "opencode" {
		t.Errorf("Binary/LaunchTemplate = %q/%q, want opencode (probed, then launched by absolute path)", at.Binary, at.LaunchTemplate)
	}
	if at.LastMessageKey != "last_assistant_message" {
		t.Errorf("LastMessageKey = %q, want the plugin's key", at.LastMessageKey)
	}
	if !slices.Equal(at.StartupArgs, []string{"--standalone"}) {
		t.Errorf("StartupArgs = %q, want --standalone (the plugin and env reach only a private server)", at.StartupArgs)
	}
	if len(at.CompletionHookArgs) != 0 || at.LaunchSetup == "" {
		t.Errorf("CompletionHookArgs = %q, LaunchSetup set = %v; want the hook from the launch setup", at.CompletionHookArgs, at.LaunchSetup != "")
	}
	if at.Install == nil || at.Install.Command == "" || at.Install.Login == "" {
		t.Errorf("Install = %+v", at.Install)
	}
	if !slices.Equal(at.InterruptKeys, []string{"Escape", "Escape"}) {
		t.Errorf("InterruptKeys = %q", at.InterruptKeys)
	}
	vc := at.VersionCheck
	if vc == nil || vc.Min != "2.5.1" || vc.Requires == "" || vc.Command != "opencode --version" {
		t.Fatalf("VersionCheck = %+v, want opencode --version with the verified floor 2.5.1", vc)
	}
	for out, ok := range map[string]bool{"opencode v2.5.1": true, "2.6.0": true, "opencode v2.4.2": false, "1.17.10": false} {
		v, err := vc.Parse(out)
		if err != nil {
			t.Fatalf("Parse(%q): %v", out, err)
		}
		if err := router.CheckVersionRange(v, vc.Min, vc.Max); (err == nil) != ok {
			t.Errorf("%q accepted = %v, want %v", out, err == nil, ok)
		}
	}
	d := strings.ToLower(at.Description)
	if !strings.Contains(d, "opencode") || !strings.Contains(d, "explicitly") {
		t.Errorf("Description = %q, want it to name opencode and say it is chosen only when asked for", at.Description)
	}
}

// opencode's TUI takes no model or effort flag, so a pin fails the launch.
func TestOpenCode_TakesNoPin(t *testing.T) {
	reg := router.AgentTypeRegistry{"opencode": agents.OpenCode()}
	if err := reg.CheckAgentArgs("opencode", registry.AgentArgs{Model: "opencode-go/glm-5.3-flash"}); err == nil {
		t.Error("opencode took a model pin")
	}
	if err := reg.CheckAgentArgs("opencode", registry.AgentArgs{}); err != nil {
		t.Errorf("no pin: %v", err)
	}
}

// The default posture is opencode's own permission rules: never --auto,
// and a target asking for a stricter mode than opencode can be told
// doesn't launch it.
func TestOpenCode_Profile(t *testing.T) {
	at := agents.OpenCode()
	p := at.Profile
	if len(p.PermissionArgs) != 0 {
		t.Errorf("PermissionArgs = %q, want none", p.PermissionArgs)
	}
	if !p.StrictModes || len(p.PermissionModes) != 1 || p.PermissionModes[registry.PermissionModeAuto] == nil {
		t.Errorf("modes = %v strict %v, want only auto, strictly", p.PermissionModes, p.StrictModes)
	}
	if !p.PromptAsArg || p.PromptFlag != "--prompt" {
		t.Errorf("PromptAsArg/PromptFlag = %v/%q, want the first message in --prompt", p.PromptAsArg, p.PromptFlag)
	}
	if p.TrustArgs != nil || p.TrustCommand != nil {
		t.Error("opencode has no trust dialog, want no trust step")
	}
	// The whole launch command is checked in router (TestOpenCodeLaunchCommand).
	perm := &registry.Attention{Kind: registry.AttentionPermission}
	if prev, next := at.OptionKeys(perm); prev != "Left" || next != "Right" {
		t.Errorf("permission keys = %s/%s, want Left/Right", prev, next)
	}
	if prev, next := at.OptionKeys(&registry.Attention{Kind: registry.AttentionQuestion}); prev != "Up" || next != "Down" {
		t.Errorf("question keys = %s/%s, want Up/Down", prev, next)
	}
}

// `opencode auth list` (2.5.1): a row per credential, nothing when none.
func TestOpenCode_AuthCheck(t *testing.T) {
	ac := agents.OpenCode().AuthCheck
	for out, want := range map[string]string{
		"OpenCode Go  API key                     stored\n":                                                registry.AgentAuthLoggedIn,
		"OpenCode     OPENCODE_API_KEY            environment\n":                                           registry.AgentAuthLoggedIn,
		"Anthropic    Anthropic                   stored\nOpenRouter   OPENROUTER_API_KEY   environment\n": registry.AgentAuthLoggedIn,
		"":         registry.AgentAuthLoggedOut,
		"\n  \n":   registry.AgentAuthLoggedOut,
		"error: x": registry.AgentAuthUnknown,
	} {
		if got := ac.Status(out); got != want {
			t.Errorf("Status(%q) = %q, want %q", out, got, want)
		}
	}
}

// LOOM-301: the prompt reader on screens captured from opencode 2.5.1.
func TestDetectOpenCodePrompt(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	perm := agents.DetectOpenCodePrompt(read("opencode-permission.txt"))
	if perm == nil {
		t.Fatal("permission screen: no prompt found")
	}
	if perm.Kind != registry.AttentionPermission || perm.Title != "Permission required" || perm.Detail != "$ echo hi-from-test" ||
		perm.Selected != 0 {
		t.Errorf("permission = %+v", perm)
	}
	if got := labels(perm); !slices.Equal(got, []string{"Allow once", "Always allow", "Reject"}) {
		t.Errorf("permission options = %q", got)
	}

	q := agents.DetectOpenCodePrompt(read("opencode-question.txt"))
	if q == nil {
		t.Fatal("question screen: no prompt found")
	}
	if q.Kind != registry.AttentionQuestion || q.Title != "Questions" || q.Question != "Do you prefer red or blue?" {
		t.Errorf("question = %+v", q)
	}
	if got := labels(q); !slices.Equal(got, []string{"Red", "Blue", "Type your own answer"}) {
		t.Errorf("question options = %q", got)
	}
	if q.Options[0].Description != "You prefer red" || q.Options[2].Description != "" {
		t.Errorf("question descriptions = %+v", q.Options)
	}

	for _, name := range []string{"opencode-idle.txt", "claude-permission.txt", "codex-approval.txt"} {
		if a := agents.DetectOpenCodePrompt(read(name)); a != nil {
			t.Errorf("%s: prompt %+v, want none", name, a)
		}
	}
	// A reply that quotes the key line isn't a prompt: it isn't the last
	// thing on the pane.
	quoted := strings.Replace(read("opencode-idle.txt"), "I'll go with.", "I'll go with.\n  ┃   Allow once   Reject   ⇆ select  enter confirm", 1)
	if a := agents.DetectOpenCodePrompt(quoted); a != nil {
		t.Errorf("quoted keys: prompt %+v, want none", a)
	}
	// Nor is one at the very bottom of the pane (no input box below it,
	// as while the TUI redraws) that isn't in opencode's prompt box: a
	// reply's lines have no "┃" gutter.
	for name, reply := range map[string]string{
		"question": "     Here is how it looks:\n     Questions\n     1. Red\n     2. Blue\n     ↑↓ select  enter submit  esc dismiss\n",
		"permission": "     Here is how it looks:\n     △ Permission required\n     $ ls\n" +
			"      Allow once   Always allow   Reject     ⇆ select  enter confirm\n",
	} {
		if a := agents.DetectOpenCodePrompt(reply); a != nil {
			t.Errorf("%s quoted in a reply: prompt %+v, want none", name, a)
		}
		// The same lines inside the box are a prompt.
		boxed := regexp.MustCompile(`(?m)^     `).ReplaceAllString(reply, "  ┃  ")
		if a := agents.DetectOpenCodePrompt(boxed); a == nil {
			t.Errorf("%s in the prompt box: no prompt found", name)
		}
	}
}

func labels(a *registry.Attention) []string {
	var out []string
	for _, o := range a.Options {
		out = append(out, o.Label)
	}
	return out
}

// fakeOpenCode is a stand-in CLI for the launch setup: it prints its
// arguments and what the setup exported for it.
const fakeOpenCode = `#!/bin/sh
printf 'args:'; for a in "$@"; do printf '<%s>' "$a"; done; echo
printf 'config:%s\n' "$OPENCODE_CONFIG_CONTENT"
printf 'autoupdate-off:%s\n' "$OPENCODE_DISABLE_AUTOUPDATE"
`

// runOpenCodeSetup runs the adapter's launch setup the way the pane does
// (sh -c SETUP loomux-launch CLI ARGS…) with env set, returning its
// output and error.
func runOpenCodeSetup(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(cli, []byte(fakeOpenCode), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{"-c", agents.OpenCode().LaunchSetup, "loomux-launch", cli}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "LOOMUX_") && !strings.HasPrefix(kv, "OPENCODE_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// LOOM-301: the launch setup writes the plugin beside the marker,
// privately, points opencode at it, and execs the CLI with its
// arguments intact.
func TestOpenCode_LaunchSetupWritesPluginAndExecs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "markers")
	marker := filepath.Join(dir, "task-1.done")
	out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=" + marker}, "--standalone", "--prompt=it's $(x) \"q\"")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	pluginDir := filepath.Join(dir, "opencode-plugin")
	got, err := os.ReadFile(filepath.Join(pluginDir, "server.js"))
	if err != nil || string(got) != agents.OpenCodePlugin {
		t.Fatalf("plugin = %d bytes (err %v), want the embedded plugin (%d bytes)", len(got), err, len(agents.OpenCodePlugin))
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, pluginDir: 0o700, filepath.Join(pluginDir, "server.js"): 0o600} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v (err %v), want %v", path, fi.Mode().Perm(), err, want)
		}
	}
	if !strings.Contains(out, "args:<--standalone><--prompt=it's $(x) \"q\">\n") {
		t.Errorf("CLI args wrong:\n%s", out)
	}
	cfgLine := strings.TrimPrefix(strings.Split(strings.SplitAfter(out, "config:")[1], "\n")[0], "")
	var cfg struct {
		Plugin []string `json:"plugin"`
	}
	if err := json.Unmarshal([]byte(cfgLine), &cfg); err != nil || !slices.Equal(cfg.Plugin, []string{pluginDir}) {
		t.Errorf("OPENCODE_CONFIG_CONTENT = %q (%v), want plugin [%q]", cfgLine, err, pluginDir)
	}
	if !strings.Contains(out, "autoupdate-off:1\n") {
		t.Errorf("OPENCODE_DISABLE_AUTOUPDATE not set:\n%s", out)
	}
	if entries, _ := os.ReadDir(pluginDir); len(entries) != 1 {
		t.Errorf("plugin dir holds %d entries, want only server.js (no temp file left)", len(entries))
	}

	// A second launch leaves an unchanged plugin alone: opencode watches
	// it, and a rewrite would reload it in every running opencode.
	before, _ := os.Stat(filepath.Join(pluginDir, "server.js"))
	if out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=" + filepath.Join(dir, "task-2.done")}); err != nil {
		t.Fatalf("second setup: %v\n%s", err, out)
	}
	after, _ := os.Stat(filepath.Join(pluginDir, "server.js"))
	if !os.SameFile(before, after) {
		t.Error("an unchanged plugin was replaced")
	}
	// A stale one is replaced.
	if err := os.WriteFile(filepath.Join(pluginDir, "server.js"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=" + marker}); err != nil {
		t.Fatalf("third setup: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(pluginDir, "server.js")); string(got) != agents.OpenCodePlugin {
		t.Error("a stale plugin was kept")
	}
}

// Without LOOMUX_MARKER_PATH the setup just runs the CLI.
func TestOpenCode_LaunchSetupWithoutMarkerJustRuns(t *testing.T) {
	out, err := runOpenCodeSetup(t, nil, "x")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "args:<x>\nconfig:\n") {
		t.Errorf("output = %q, want the CLI run with no config of ours", out)
	}
}

// A marker path that can't go into JSON as it is, or a plugin that
// can't be written, ends the launch with an error instead of running
// opencode without its completion signal.
func TestOpenCode_LaunchSetupFailsClosed(t *testing.T) {
	base := t.TempDir()
	readOnly := filepath.Join(base, "ro")
	if err := os.Mkdir(readOnly, 0o500); err != nil {
		t.Fatal(err)
	}
	for name, marker := range map[string]string{
		"quote":     filepath.Join(base, `a"b`, "t.done"),
		"backslash": filepath.Join(base, `a\b`, "t.done"),
		"newline":   filepath.Join(base, "a\nb", "t.done"),
		"read-only": filepath.Join(readOnly, "t.done"),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "read-only" && os.Geteuid() == 0 {
				t.Skip("root writes anywhere")
			}
			out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=" + marker}, "x")
			if err == nil {
				t.Fatalf("setup succeeded:\n%s", out)
			}
			if strings.Contains(out, "args:") {
				t.Errorf("the CLI ran:\n%s", out)
			}
			if !strings.Contains(out, "loomux:") {
				t.Errorf("no reason given:\n%s", out)
			}
		})
	}
}

// review of #606: opencode runs what it loads from the plugin
// directory, so the setup refuses to start it when another user could
// write there or to the marker directory: a configured
// LOOMUX_MARKER_DIR is used as it is.
func TestOpenCode_LaunchSetupRefusesSharedDirectories(t *testing.T) {
	cases := map[string]func(t *testing.T, base string) string{
		"world-writable marker dir": func(t *testing.T, base string) string {
			m := filepath.Join(base, "shared")
			mustMkdir(t, m, 0o777)
			return m
		},
		"group-writable plugin dir": func(t *testing.T, base string) string {
			m := filepath.Join(base, "m")
			mustMkdir(t, m, 0o700)
			mustMkdir(t, filepath.Join(m, "opencode-plugin"), 0o770)
			return m
		},
		"symlinked plugin dir": func(t *testing.T, base string) string {
			m := filepath.Join(base, "m")
			mustMkdir(t, m, 0o700)
			other := filepath.Join(base, "elsewhere")
			mustMkdir(t, other, 0o700)
			if err := os.Symlink(other, filepath.Join(m, "opencode-plugin")); err != nil {
				t.Fatal(err)
			}
			return m
		},
		"writable non-sticky parent": func(t *testing.T, base string) string {
			open := filepath.Join(base, "open")
			mustMkdir(t, open, 0o777)
			m := filepath.Join(open, "m")
			mustMkdir(t, m, 0o700)
			return m
		},
		"symlinked marker dir": func(t *testing.T, base string) string {
			real := filepath.Join(base, "real")
			mustMkdir(t, real, 0o700)
			m := filepath.Join(base, "link")
			if err := os.Symlink(real, m); err != nil {
				t.Fatal(err)
			}
			return m
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			m := setup(t, t.TempDir())
			out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=" + filepath.Join(m, "t.done")}, "x")
			if err == nil || strings.Contains(out, "args:") {
				t.Fatalf("setup started opencode (err %v):\n%s", err, out)
			}
			if !strings.Contains(out, "loomux: ") || !strings.Contains(out, "not starting opencode") {
				t.Errorf("reason = %q", out)
			}
		})
	}

	// A sticky world-writable parent (as /tmp is) is fine: no one else
	// can rename what's in it.
	sticky := filepath.Join(t.TempDir(), "sticky")
	mustMkdir(t, sticky, 0o777|os.ModeSticky)
	m := filepath.Join(sticky, "m")
	mustMkdir(t, m, 0o700)
	if out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=" + filepath.Join(m, "t.done")}, "x"); err != nil || !strings.Contains(out, "args:") {
		t.Errorf("under a sticky parent: err %v\n%s", err, out)
	}

	// A relative marker path has no directories to check.
	if out, err := runOpenCodeSetup(t, []string{"LOOMUX_MARKER_PATH=markers/t.done"}, "x"); err == nil || !strings.Contains(out, "not absolute") {
		t.Errorf("relative marker path: err %v\n%s", err, out)
	}
}

func mustMkdir(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.Mkdir(dir, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil { // past the umask
		t.Fatal(err)
	}
}

// The plugin's own logic, run under Node with opencode's event shapes
// (recorded from opencode 2.5.1). Skipped where there is no node.
func TestOpenCode_PluginSignalsTurnEnds(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "plugin.mjs"), []byte(agents.OpenCodePlugin), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "driver.mjs"), []byte(openCodePluginDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, filepath.Join(dir, "driver.mjs"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "DRIVER_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("driver: %v\n%s", err, out)
	}
}

// openCodePluginDriver feeds the plugin event sequences and checks what
// it signals; it exits non-zero, saying why, on the first wrong one.
const openCodePluginDriver = `
import assert from "node:assert/strict";
import { existsSync, readFileSync, mkdirSync } from "node:fs";
import { join } from "node:path";
const plugin = await import(join(process.env.DRIVER_DIR, "plugin.mjs"));

const ev = (type, data) => ({ type, data });
async function run(events, opts) {
  const got = [];
  const handle = plugin.createTracker((id, outcome, text) => got.push({ id, outcome, text }), opts);
  for (const e of events) await handle(e);
  return got;
}

// A plain turn: its last text is the reply.
assert.deepEqual(await run([
  ev("session.execution.started", { sessionID: "root" }),
  ev("session.text.ended", { sessionID: "root", text: "first" }),
  ev("session.text.ended", { sessionID: "root", text: "PONG" }),
  ev("session.execution.succeeded", { sessionID: "root" }),
]), [{ id: "root", outcome: "succeeded", text: "PONG" }], "plain turn");

// Failed and interrupted turns end too.
assert.deepEqual(await run([ev("session.execution.failed", { sessionID: "root" })]),
  [{ id: "root", outcome: "failed", text: "" }], "failed turn");

// A subagent's own end never counts; the parent's does.
assert.deepEqual(await run([
  ev("session.execution.started", { sessionID: "root" }),
  ev("session.created", { sessionID: "kid", parentID: "root" }),
  ev("session.execution.started", { sessionID: "kid" }),
  ev("session.text.ended", { sessionID: "kid", text: "CHILD" }),
  ev("session.execution.succeeded", { sessionID: "kid" }),
  ev("session.text.ended", { sessionID: "root", text: "DONE" }),
  ev("session.execution.succeeded", { sessionID: "root" }),
]), [{ id: "root", outcome: "succeeded", text: "DONE" }], "subagent turn");

// Timers the test fires by hand.
function fakeTimers() {
  const pending = new Map();
  let n = 0;
  return {
    setTimer: (fn, ms) => { pending.set(++n, { fn, ms }); return n; },
    clearTimer: (id) => pending.delete(id),
    fire() { for (const [id, t] of [...pending]) { pending.delete(id); t.fn(); } },
    pending,
  };
}

// The parent ending while a subagent still runs isn't the end: the
// subagent's result wakes it, and its next end is. The grace timer set
// when the subagent finished is cancelled by the wake.
{
  const timers = fakeTimers();
  const got = [];
  const handle = plugin.createTracker((id, outcome, text) => got.push({ id, outcome, text }), { ...timers, graceMs: 10000 });
  for (const e of [
    ev("session.execution.started", { sessionID: "root" }),
    ev("session.created", { sessionID: "kid", parentID: "root" }),
    ev("session.execution.started", { sessionID: "kid" }),
    ev("session.text.ended", { sessionID: "root", text: "waiting for it" }),
    ev("session.execution.succeeded", { sessionID: "root" }),
    ev("session.execution.succeeded", { sessionID: "kid" }),
  ]) await handle(e);
  assert.deepEqual(got, [], "ended while its subagent ran");
  assert.equal(timers.pending.size, 1, "a grace timer once the subagent finished");
  assert.equal([...timers.pending.values()][0].ms, 10000);
  for (const e of [
    ev("session.execution.started", { sessionID: "root" }),
    ev("session.text.ended", { sessionID: "root", text: "all done" }),
    ev("session.execution.succeeded", { sessionID: "root" }),
  ]) await handle(e);
  assert.equal(timers.pending.size, 0, "the wake cancels the grace timer");
  assert.deepEqual(got, [{ id: "root", outcome: "succeeded", text: "all done" }], "background subagent");
}

// A parent that isn't woken after its subagent finishes still ends,
// once the grace period is over, with the end it was held at.
{
  const timers = fakeTimers();
  const got = [];
  const handle = plugin.createTracker((id, outcome, text) => got.push({ id, outcome, text }), timers);
  for (const e of [
    ev("session.execution.started", { sessionID: "root" }),
    ev("session.created", { sessionID: "kid", parentID: "root" }),
    ev("session.execution.started", { sessionID: "kid" }),
    ev("session.text.ended", { sessionID: "root", text: "started it" }),
    ev("session.execution.succeeded", { sessionID: "root" }),
    ev("session.execution.failed", { sessionID: "kid" }),
  ]) await handle(e);
  assert.deepEqual(got, []);
  timers.fire();
  assert.deepEqual(got, [{ id: "root", outcome: "succeeded", text: "started it" }], "held end released");
  timers.fire();
  assert.equal(got.length, 1, "released once");
}

// An interrupt hands control back at once, subagent or not.
assert.deepEqual(await run([
  ev("session.created", { sessionID: "kid", parentID: "root" }),
  ev("session.execution.started", { sessionID: "kid" }),
  ev("session.execution.interrupted", { sessionID: "root", reason: "user" }),
]), [{ id: "root", outcome: "interrupted", text: "" }], "interrupt");

// A session first seen without its session.created event is placed by
// asking opencode: a subagent's end then doesn't count. A placed
// session isn't asked about again; one whose lookup failed is, and
// meanwhile counts as top-level.
{
  const asked = [];
  let flaky = true;
  const got = await run([
    ev("session.execution.started", { sessionID: "early-kid" }),
    ev("session.execution.succeeded", { sessionID: "early-kid" }),
    ev("session.execution.succeeded", { sessionID: "root" }),
    ev("session.execution.started", { sessionID: "late-kid" }),
    ev("session.execution.succeeded", { sessionID: "late-kid" }),
  ], { lookupSession: async (id) => {
    asked.push(id);
    if (id === "early-kid") return { id, parentID: "root" };
    if (id === "late-kid") {
      if (flaky) { flaky = false; throw new Error("busy"); }
      return { id, parentID: "root" };
    }
    return { id };
  } });
  assert.deepEqual(got, [{ id: "root", outcome: "succeeded", text: "" }], "ancestry from opencode");
  assert.deepEqual(asked, ["early-kid", "root", "late-kid", "late-kid"], "placed once; a failed lookup asked again");
}

// The turn belongs to the session that got the user's message: another
// top-level session (a person's, in the same TUI) ending doesn't end it,
// nor does a subagent of that one hold it. A user message to the other
// session moves the turn there.
{
  const user = (id) => ev("session.inbox.enqueued", { sessionID: id, item: { type: "user", payload: { text: "hi" } } });
  assert.deepEqual(await run([
    ev("session.created", { sessionID: "mine" }),
    ev("session.created", { sessionID: "theirs" }),
    ev("session.created", { sessionID: "their-kid", parentID: "theirs" }),
    user("mine"),
    ev("session.execution.started", { sessionID: "mine" }),
    ev("session.execution.started", { sessionID: "their-kid" }),
    ev("session.execution.succeeded", { sessionID: "theirs" }),
    ev("session.text.ended", { sessionID: "mine", text: "MINE" }),
    ev("session.execution.succeeded", { sessionID: "mine" }),
  ]), [{ id: "mine", outcome: "succeeded", text: "MINE" }], "only the active session's end counts");

  assert.deepEqual(await run([
    user("mine"),
    ev("session.execution.succeeded", { sessionID: "mine" }),
    user("theirs"),
    ev("session.inbox.enqueued", { sessionID: "mine", item: { type: "synthetic" } }),
    ev("session.execution.succeeded", { sessionID: "mine" }),
    ev("session.execution.succeeded", { sessionID: "theirs" }),
  ]), [
    { id: "mine", outcome: "succeeded", text: "" },
    { id: "theirs", outcome: "succeeded", text: "" },
  ], "a user message moves the turn; other inbox items don't");
}

// A subagent starting while the held end's grace timer runs cancels it;
// the timer is set again when that one finishes too.
{
  const timers = fakeTimers();
  const got = [];
  const handle = plugin.createTracker((id, outcome, text) => got.push({ id, outcome, text }), timers);
  for (const e of [
    ev("session.created", { sessionID: "a", parentID: "root" }),
    ev("session.created", { sessionID: "b", parentID: "root" }),
    ev("session.execution.started", { sessionID: "a" }),
    ev("session.execution.succeeded", { sessionID: "root" }),
    ev("session.execution.succeeded", { sessionID: "a" }),
  ]) await handle(e);
  assert.equal(timers.pending.size, 1);
  await handle(ev("session.execution.started", { sessionID: "b" }));
  assert.equal(timers.pending.size, 0, "a new subagent cancels the grace timer");
  timers.fire();
  assert.deepEqual(got, []);
  await handle(ev("session.execution.succeeded", { sessionID: "b" }));
  assert.equal(timers.pending.size, 1, "set again when the last one finishes");
  timers.fire();
  assert.deepEqual(got, [{ id: "root", outcome: "succeeded", text: "" }]);
}

// A subagent whose end this plugin missed doesn't hold the turn: before
// holding, opencode is asked, and one that is idle is dropped.
assert.deepEqual(await run([
  ev("session.created", { sessionID: "kid", parentID: "root" }),
  ev("session.execution.started", { sessionID: "kid" }),
  ev("session.execution.succeeded", { sessionID: "root" }),
], { lookupSession: async (id) => (id === "kid"
  ? { id, parentID: "root", time: { busy: 100, idle: 200 } }
  : { id }) }), [{ id: "root", outcome: "succeeded", text: "" }], "idle subagent dropped");
assert.deepEqual(await run([
  ev("session.created", { sessionID: "kid", parentID: "root" }),
  ev("session.execution.started", { sessionID: "kid" }),
  ev("session.execution.succeeded", { sessionID: "root" }),
], { lookupSession: async (id) => (id === "kid"
  ? { id, parentID: "root", time: { busy: 300, idle: 200 } }
  : { id }) }), [], "busy subagent holds");

// Other events and malformed ones are ignored.
assert.deepEqual(await run([
  ev("permission.asked", { sessionID: "root" }), ev("session.step.ended", { sessionID: "root" }),
  { type: "session.execution.succeeded" }, null, {},
]), [], "noise");

// writeMarker: the payload, then the marker, in a directory it creates.
const marker = join(process.env.DRIVER_DIR, "m", "task.done");
plugin.writeMarker(marker, "root", "succeeded", "hello \"there\"");
assert.ok(existsSync(marker), "marker written");
assert.deepEqual(JSON.parse(readFileSync(marker + ".reply", "utf8")),
  { last_assistant_message: "hello \"there\"", outcome: "succeeded", session_id: "root" });
assert.ok(!existsSync(marker + ".reply.tmp"), "temp payload left");

// setup(): nothing without LOOMUX_MARKER_PATH; with it, a finished turn
// on the event stream writes the marker.
assert.equal(plugin.default.id, "loomux-completion");
delete process.env.LOOMUX_MARKER_PATH;
let subscribed = false;
await plugin.default.setup({ event: { subscribe() { subscribed = true; return (async function* () {})(); } } });
assert.ok(!subscribed, "subscribed without a marker path");
const live = join(process.env.DRIVER_DIR, "live", "task.done");
process.env.LOOMUX_MARKER_PATH = live;
await plugin.default.setup({ session: { get: async () => ({ id: "s" }) }, event: { subscribe() { return (async function* () {
  yield ev("session.execution.started", { sessionID: "s" });
  yield ev("session.text.ended", { sessionID: "s", text: "ok" });
  yield ev("session.execution.succeeded", { sessionID: "s" });
})(); } } });
for (let i = 0; i < 50 && !existsSync(live); i++) await new Promise((r) => setTimeout(r, 10));
assert.ok(existsSync(live), "setup's stream wrote no marker");
assert.equal(JSON.parse(readFileSync(live + ".reply", "utf8")).last_assistant_message, "ok");
console.log("ok");
`
