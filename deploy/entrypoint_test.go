package deploy_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runEntrypoint runs entrypoint.sh with args, its loomuxd a fake that
// prints its arguments, HOME a fresh directory and LOOMUX_SSH_SOURCE
// src; it returns stdout, stderr and HOME.
func runEntrypoint(t *testing.T, src string, args ...string) (stdout, stderr, home string) {
	t.Helper()
	dir := t.TempDir()
	script, err := os.ReadFile("entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	const exe = "LOOMUXD=/usr/local/bin/loomuxd\n"
	if !strings.Contains(string(script), exe) {
		t.Fatalf("entrypoint.sh no longer sets %q", strings.TrimSpace(exe))
	}
	fake := filepath.Join(dir, "loomuxd")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"loomuxd $*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	patched := filepath.Join(dir, "entrypoint.sh")
	if err := os.WriteFile(patched, []byte(strings.Replace(string(script), exe, "LOOMUXD="+fake+"\n", 1)), 0o755); err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{patched}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "LOOMUX_SSH_SOURCE=" + src}
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("entrypoint.sh %v: %v\n%s", args, err, errOut.String())
	}
	return out.String(), errOut.String(), home
}

// LOOM-349: a one-shot utility run gets no SSH set-up and prints
// nothing of the entrypoint's own, with or without the stray loomuxd.
func TestEntrypointUtilityRunsSkipSSH(t *testing.T) {
	src := filepath.Join(t.TempDir(), "ssh")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "id_ed25519"), []byte("key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-hash-password"}, {"loomuxd", "-hash-password"}, {"--hash-password"}, {"-hash-password=true"},
		{"-message", "hi", "-hash-password"}, {"-message=hi", "-version"},
		{"-version=false", "-version"}, {"-hash-password=false", "-help"},
		{"-version"}, {"-help"}, {"agents", "list"}, {"loomuxd", "agents", "list"},
	} {
		for _, from := range []string{src, filepath.Join(t.TempDir(), "absent")} {
			stdout, stderr, home := runEntrypoint(t, from, args...)
			want := "loomuxd " + strings.Join(strings.Fields(strings.TrimPrefix(strings.Join(args, " "), "loomuxd ")), " ") + "\n"
			if stdout != want || stderr != "" {
				t.Errorf("%v (ssh source %s): stdout %q stderr %q; want stdout %q and no stderr", args, filepath.Base(from), stdout, stderr, want)
			}
			if _, err := os.Stat(filepath.Join(home, ".ssh")); !os.IsNotExist(err) {
				t.Errorf("%v: made ~/.ssh (%v)", args, err)
			}
		}
	}
}

// Runs that start the server (or dispatch with -message) keep the SSH
// set-up, however the utility flags appear in them.
func TestEntrypointServerRunsKeepSSH(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent")
	for _, args := range [][]string{
		{}, {"-message", "hi"}, {"-hash-password=false", "-message", "hi"}, {"-message", "-hash-password"},
		{"-message", "hi", "--", "-version"}, {"stray", "-version"},
		{"-version", "-version=false"}, {"-hash-password", "--hash-password=0"},
	} {
		stdout, stderr, _ := runEntrypoint(t, absent, args...)
		if !strings.Contains(stderr, "no hand-written SSH config installed") {
			t.Errorf("%q: stderr %q, want the SSH step's line", args, stderr)
		}
		if want := strings.TrimRight("loomuxd "+strings.Join(args, " "), " ") + "\n"; strings.TrimRight(stdout, " \n")+"\n" != want {
			t.Errorf("%q: stdout %q, want %q", args, stdout, want)
		}
	}
}

// A server start without the SSH mount says what that means for the
// targets plugins and Loomux manage, not "local targets only".
func TestEntrypointServerStartWithoutSSH(t *testing.T) {
	stdout, stderr, _ := runEntrypoint(t, filepath.Join(t.TempDir(), "absent"))
	if stdout != "loomuxd \n" {
		t.Errorf("stdout = %q, want the server started", stdout)
	}
	if strings.Contains(stderr, "local targets only") || !strings.Contains(stderr, "Plugin machines (Docker, Kubernetes)") ||
		!strings.Contains(stderr, "Loomux-managed key") || !strings.Contains(stderr, "docs/deploy/ssh.md") {
		t.Errorf("stderr = %q", stderr)
	}
}

// A server start with the mount copies it into ~/.ssh, mode 0600.
func TestEntrypointServerStartInstallsSSH(t *testing.T) {
	src := filepath.Join(t.TempDir(), "ssh")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"id_ed25519", "known_hosts"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stdout, stderr, home := runEntrypoint(t, src, "loomuxd", "-message", "hi")
	if stdout != "loomuxd -message hi\n" {
		t.Errorf("stdout = %q", stdout)
	}
	if !strings.Contains(stderr, "installed into "+home+"/.ssh: id_ed25519 known_hosts") {
		t.Errorf("stderr = %q", stderr)
	}
	fi, err := os.Stat(filepath.Join(home, ".ssh", "id_ed25519"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the key in ~/.ssh: %v, %v", fi, err)
	}
}
