package router

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// LOOM-351: the start script runs the agent detached, with stdin closed
// and no terminal, its stdout and stderr to files, and records its exit
// status last. Run here by a real sh against a stand-in CLI.
func TestOneShotStartScript_RealShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	ws := filepath.Join(dir, "ws")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "fake-cli")
	// Prints where it ran and what it was given, reports whether stdin is
	// a terminal and what it holds, writes to stderr, exits 3.
	script := `#!/bin/sh
pwd
printf 'args:'; for a in "$@"; do printf ' [%s]' "$a"; done; echo
if [ -t 0 ]; then echo "stdin: tty"; else echo "stdin: $(cat | wc -c) bytes"; fi
echo "task: $LOOMUX_TASK_ID"
echo "progress on stderr" >&2
exit 3
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(dir, "job")
	launch := shellQuote(cli) + " exec -- " + shellQuote("review; $(touch "+filepath.Join(dir, "pwned")+")")
	start := oneShotStartScript(job, ws, oneShotPrefix("", "LOOMUX_TASK_ID='t-1' ", launch), time.Minute)
	cmd := exec.Command(sh)
	cmd.Stdin = strings.NewReader("{\n" + start + "\n} </dev/null\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start script: %v: %s", err, out)
	}

	deadline := time.Now().Add(10 * time.Second)
	var rc []byte
	for time.Now().Before(deadline) {
		if rc, err = os.ReadFile(filepath.Join(job, "rc")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strings.TrimSpace(string(rc)) != "3" {
		t.Fatalf("rc = %q, %v; want 3", rc, err)
	}
	out, _ := os.ReadFile(filepath.Join(job, "out"))
	errOut, _ := os.ReadFile(filepath.Join(job, "err"))
	for _, want := range []string{ws + "\n", "args: [exec] [--] [review; $(touch " + filepath.Join(dir, "pwned") + ")]",
		"stdin: 0 bytes", "task: t-1"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("stdout = %q, want it to contain %q", out, want)
		}
	}
	if strings.Contains(string(out), "progress") || !strings.Contains(string(errOut), "progress on stderr") {
		t.Errorf("stdout %q / stderr %q: stderr not kept apart", out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Error("the prompt ran as shell")
	}
	if pid, err := os.ReadFile(filepath.Join(job, "pid")); err != nil || strings.TrimSpace(string(pid)) == "" {
		t.Errorf("pid = %q, %v", pid, err)
	}
	if fi, err := os.Stat(job); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("job dir mode = %v, %v; want 0700", fi.Mode().Perm(), err)
	}
}

// The prompt is one argument after "--", whatever it holds, and the
// headless form's flags come first: permission, then persona and pin.
func TestOneShotCommand(t *testing.T) {
	at := AgentType{LaunchTemplate: "claude", OneShot: &OneShotArgs{
		Args:            []string{"-p", "--output-format", "text"},
		PermissionArgs:  []string{"--permission-mode", "auto"},
		PermissionModes: map[string][]string{"manual": {"--permission-mode", "manual"}},
	}}
	got := at.oneShotCommand("-- --model fable", "manual", []string{"--agent", "reviewer", "--model", "opus"})
	want := `claude '-p' '--output-format' 'text' '--permission-mode' 'manual' '--agent' 'reviewer' '--model' 'opus' '--' '-- --model fable'`
	if got != want {
		t.Errorf("command = %s\nwant      %s", got, want)
	}
	if got := at.oneShotCommand("x", "", nil); !strings.Contains(got, `'--permission-mode' 'auto'`) {
		t.Errorf("default permission args missing: %s", got)
	}
}

func TestTrimPartialRune(t *testing.T) {
	s := "héllo wörld"
	for cut := 0; cut <= len(s); cut++ {
		got := trimPartialRune(s[:cut])
		if !strings.HasPrefix(s, got) || len(got) < cut-3 {
			t.Errorf("trimPartialRune(%q) = %q", s[:cut], got)
		}
		for _, r := range got {
			if r == '\uFFFD' {
				t.Errorf("trimPartialRune(%q) = %q, left a broken rune", s[:cut], got)
			}
		}
	}
	if got := trimPartialRune("abc"); got != "abc" {
		t.Errorf("trimPartialRune(abc) = %q", got)
	}
}

// A run given up on is stopped by the TERM stopOneShot sends to its pid:
// timeout(1) passes it on, and the agent's exit is recorded.
func TestOneShotStop_RealShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("no timeout(1)")
	}
	dir := t.TempDir()
	job := filepath.Join(dir, "job")
	run := func(script string) {
		t.Helper()
		cmd := exec.Command(sh)
		cmd.Stdin = strings.NewReader("{\n" + script + "\n} </dev/null\n")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	run(oneShotStartScript(job, dir, oneShotPrefix("", "", "sleep 60"), time.Minute))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(job, "pid")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	run(`p=$(cat ` + shellQuote(job+"/pid") + ` 2>/dev/null) && [ -n "$p" ] && kill -TERM "$p" 2>/dev/null; true`)
	var rc []byte
	for time.Since(start) < 10*time.Second {
		if rc, err = os.ReadFile(filepath.Join(job, "rc")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code := strings.TrimSpace(string(rc)); code == "" || code == "0" {
		t.Fatalf("rc = %q, %v; want the stopped run's non-zero status", rc, err)
	}
}
