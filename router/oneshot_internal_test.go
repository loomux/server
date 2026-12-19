package router

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// LOOM-351: the start script runs the agent detached, with the prompt as
// its stdin (a file: no terminal, nothing written to it later, and not on
// the command line), its stdout and stderr to files, and records its exit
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
if [ -t 0 ]; then echo "stdin: tty"; else echo "stdin: [$(cat)]"; fi
echo "task: $LOOMUX_TASK_ID"
echo "progress on stderr" >&2
exit 3
`
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	job := filepath.Join(dir, "job")
	prompt := "review; $(touch " + filepath.Join(dir, "pwned") + ")\n'quoted' \"too\" `x`\nLOOMUX_PROMPT_end"
	launch := shellQuote(cli) + " exec -"
	start := oneShotStartScript(job, ws, oneShotPrefix("", "LOOMUX_TASK_ID='t-1' ", launch), prompt, time.Minute)
	if strings.Contains(launch, "review") {
		t.Fatal("the prompt is on the command line")
	}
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
	for _, want := range []string{ws + "\n", "args: [exec] [-]\n", "stdin: [" + prompt + "]", "task: t-1"} {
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
	got := at.oneShotCommand("manual", []string{"--agent", "reviewer", "--model", "opus"})
	want := `claude '-p' '--output-format' 'text' '--permission-mode' 'manual' '--agent' 'reviewer' '--model' 'opus'`
	if got != want {
		t.Errorf("command = %s\nwant      %s", got, want)
	}
	at.OneShot.StdinArgs = []string{"-"}
	if got := at.oneShotCommand("", nil); !strings.HasSuffix(got, `'--permission-mode' 'auto' '-'`) {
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
	run(oneShotStartScript(job, dir, oneShotPrefix("", "", "sleep 60"), "", time.Minute))
	// The start returns only once pid is there (review of #608).
	if pid, err := os.ReadFile(filepath.Join(job, "pid")); err != nil || strings.TrimSpace(string(pid)) == "" {
		t.Fatalf("pid right after the start = %q, %v", pid, err)
	}
	start := time.Now()
	run(oneShotStopScript(job, 20*time.Second))
	rc, err := os.ReadFile(filepath.Join(job, "rc"))
	if code := strings.TrimSpace(string(rc)); err != nil || code == "" || code == "0" {
		t.Fatalf("rc = %q, %v; want the stopped run's non-zero status, there when the stop returns", rc, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("stopping a run that honours TERM took %s", took)
	}
}

// A run that ignores TERM (with no timeout(1) to KILL it) is KILLed once
// the stop has waited (review of #608).
func TestOneShotStop_KillsWhatIgnoresTerm(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	job := t.TempDir()
	stubborn := exec.Command(sh, "-c", `trap "" TERM; while :; do sleep 1; done`)
	if err := stubborn.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- stubborn.Wait() }()
	recordRun(t, sh, job, stubborn.Process.Pid)
	cmd := exec.Command(sh)
	cmd.Stdin = strings.NewReader(oneShotStopScript(job, 2*time.Second))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "loomux: killed") {
		t.Errorf("stop = %q, %v; want it to report the KILL", out, err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = stubborn.Process.Kill()
		t.Fatal("the process outlived the stop")
	}
}

// A run given up on while its start was still running on the target
// (review of #608, round 3): a start that finds the abandoned mark runs
// nothing, and the abandon steps stop one that did start, keeping the
// mark and removing the rest.
func TestOneShotAbandon_RealShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	run := func(script string) error {
		cmd := exec.Command(sh)
		cmd.Stdin = strings.NewReader("{\n" + script + "\n} </dev/null\n")
		return cmd.Run()
	}
	dir := t.TempDir()

	early := filepath.Join(dir, "early")
	ran := filepath.Join(dir, "ran")
	if err := os.MkdirAll(early, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(early, "abandoned"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(oneShotStartScript(early, dir, oneShotPrefix("", "", "touch "+shellQuote(ran)), "p", time.Minute)); err == nil {
		t.Error("a start marked abandoned succeeded")
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(ran); err == nil {
		t.Error("a start marked abandoned ran the agent")
	}

	late := filepath.Join(dir, "late")
	if err := run(oneShotStartScript(late, dir, oneShotPrefix("", "", "sleep 60"), "p", time.Minute)); err != nil {
		t.Fatal(err)
	}
	// abandonOneShot's three steps, as it runs them.
	d := shellQuote(late)
	for _, step := range []string{"mkdir -p " + d + " && : >" + d + "/abandoned", oneShotStopScript(late, 20*time.Second),
		"cd " + d + " && rm -f " + oneShotFiles} {
		if err := run(step); err != nil {
			t.Fatalf("%q: %v", step, err)
		}
	}
	entries, _ := os.ReadDir(late)
	if len(entries) != 1 || entries[0].Name() != "abandoned" {
		t.Errorf("left in the run's directory: %v; want only the mark", entries)
	}
}

// recordRun writes pid and pidid into job as the start script would for
// process pid.
func recordRun(t *testing.T, sh, job string, pid int) {
	t.Helper()
	id := identOf(t, sh, pid)
	if id == "" {
		t.Skip("no process identity on this system (/proc or ps -o lstart)")
	}
	if err := os.WriteFile(filepath.Join(job, "pidid"), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(job, "pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func identOf(t *testing.T, sh string, pid int) string {
	t.Helper()
	out, err := exec.Command(sh, "-c", oneShotIdentFunc+"loomux_ident "+strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// startUnrelated starts a process that isn't the run, and stops it when
// the test ends.
func startUnrelated(t *testing.T, sh string) (pid int, alive func() bool) {
	t.Helper()
	other := exec.Command(sh, "-c", "sleep 60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = other.Wait(); close(done) }()
	t.Cleanup(func() { _ = other.Process.Kill(); <-done })
	return other.Process.Pid, func() bool {
		select {
		case <-done:
			return false
		case <-time.After(300 * time.Millisecond):
			return true
		}
	}
}

// A stop signals nothing once the run has ended (rc is there), nor a pid
// whose process isn't the run's (review of #608): after a restart,
// reconcile stops runs a previous loomuxd left, and their pids may name
// other processes by then.
func TestOneShotStop_LeavesAStaleOrReusedPidAlone(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	stop := func(t *testing.T, job string) string {
		t.Helper()
		out, err := exec.Command(sh, "-c", oneShotStopScript(job, 2*time.Second)).CombinedOutput()
		if err != nil {
			t.Fatalf("stop: %v: %s", err, out)
		}
		return string(out)
	}

	t.Run("rc present, pid now another live process", func(t *testing.T) {
		job := t.TempDir()
		pid, alive := startUnrelated(t, sh)
		recordRun(t, sh, job, pid) // even with an identity that matches
		if err := os.WriteFile(filepath.Join(job, "rc"), []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stop(t, job)
		if !alive() {
			t.Error("the stop signalled a run that had already ended")
		}
	})
	t.Run("no rc, pid reused by another process", func(t *testing.T) {
		job := t.TempDir()
		pid, alive := startUnrelated(t, sh)
		recordRun(t, sh, job, pid)
		// The run's own process had another start time.
		if err := os.WriteFile(filepath.Join(job, "pidid"), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out := stop(t, job); !strings.Contains(out, "loomux: not stopped") {
			t.Errorf("stop = %q, want it to say it stopped nothing", out)
		}
		if !alive() {
			t.Error("the stop signalled a process that isn't the run's")
		}
	})
	t.Run("no identity recorded", func(t *testing.T) {
		job := t.TempDir()
		pid, alive := startUnrelated(t, sh)
		if err := os.WriteFile(filepath.Join(job, "pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stop(t, job)
		if !alive() {
			t.Error("the stop signalled a pid it couldn't tell was the run's")
		}
	})
	t.Run("the run itself", func(t *testing.T) {
		job := t.TempDir()
		pid, alive := startUnrelated(t, sh)
		recordRun(t, sh, job, pid)
		stop(t, job)
		if alive() {
			t.Error("the stop left the run running")
		}
	})
}

// The start script records the run's identity before its pid, and a stop
// matches it (review of #608).
func TestOneShotStartScript_RecordsTheIdentity(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	job := filepath.Join(dir, "job")
	t.Cleanup(func() { _ = exec.Command(sh, "-c", oneShotStopScript(job, 2*time.Second)).Run() })
	if out, err := exec.Command(sh, "-c", oneShotStartScript(job, dir, oneShotPrefix("", "", "sleep 60"), "", time.Minute)).CombinedOutput(); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	pid, _ := os.ReadFile(filepath.Join(job, "pid"))
	id, _ := os.ReadFile(filepath.Join(job, "pidid"))
	n, _ := strconv.Atoi(strings.TrimSpace(string(pid)))
	if want := identOf(t, sh, n); want == "" || strings.TrimSpace(string(id)) != want {
		t.Errorf("pidid = %q, want %q (pid %d)", id, want, n)
	}
}

// The agent runs with the target's umask, not the 077 the run's files are
// made under, and its output files stay private; an env file defining D
// or T, as a credential can, doesn't redirect the run (review of #608).
func TestOneShotStartScript_UmaskAndEnvNames(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	job := filepath.Join(dir, "job")
	env := filepath.Join(dir, "env")
	elsewhere := filepath.Join(dir, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env, []byte("D="+shellQuote(elsewhere)+"\nT='echo hijacked'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := "set -a; . " + shellQuote(env) + "; set +a; "
	start := "umask 022\n" + oneShotStartScript(job, dir, oneShotPrefix(source, "", "sh -c umask"), "", time.Minute)
	if out, err := exec.Command(sh, "-c", start).CombinedOutput(); err != nil {
		t.Fatalf("start: %v: %s", err, out)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(job, "rc")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	out, err := os.ReadFile(filepath.Join(job, "out"))
	if err != nil {
		t.Fatalf("out: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "0022" && got != "022" {
		t.Errorf("the agent ran with umask %q, want the target's 022", got)
	}
	if fi, err := os.Stat(filepath.Join(job, "out")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("out mode = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("the env file's D redirected the run's files: %v", entries)
	}
	if rc, _ := os.ReadFile(filepath.Join(job, "rc")); strings.TrimSpace(string(rc)) != "0" {
		t.Errorf("rc = %q, want 0", rc)
	}
}

// A run given up on after its start's own check, while its agent runs,
// removes its files itself when it ends (review of #608): only the mark
// stays.
func TestOneShotAbandon_RunRemovesItsFiles(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	job := filepath.Join(dir, "job")
	// The "agent" is given up on while it runs: it makes the mark itself,
	// then ends.
	agent := "touch " + shellQuote(filepath.Join(job, "abandoned")) + "; echo output"
	// The start may report it given up on, or not, depending on which
	// side saw the mark first: either way the files go.
	_ = exec.Command(sh, "-c", oneShotStartScript(job, dir, oneShotPrefix("", "", "sh -c "+shellQuote(agent)), "secret prompt", time.Minute)).Run()
	deadline := time.Now().Add(10 * time.Second)
	var names []string
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(job)
		names = names[:0]
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if len(names) == 1 && names[0] == "abandoned" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("left in the run's directory: %v; want only the mark", names)
}

func TestWithholdPartialKeys(t *testing.T) {
	const b, e, w = "-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----", oneShotKeyWithheld
	for _, c := range []struct{ in, want string }{
		{"plain text", "plain text"},
		{"[redacted] fine", "[redacted] fine"},
		{"before " + b + "\nMIIE...", "before " + w},
		{"...MIIE\n" + e + " after", w + " after"},
		{"...MIIE\n" + e + " mid " + b + "\nMIIE", w + " mid " + w},
		{"a" + e + "b" + e + "c", w + "c"},
	} {
		if got := withholdPartialKeys(c.in); got != c.want {
			t.Errorf("withholdPartialKeys(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
