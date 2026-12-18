package router

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The pane's guard (review of #607, round 3) runs the persona check where
// the agent starts and ends the pane before the agent if it fails.
func TestPersonaGuard_RealShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	run := func(check string) (int, string) {
		cmd := exec.Command(sh, "-c", personaGuard(`it's "x"`, check)+"touch "+shellQuote(ran))
		out, err := cmd.CombinedOutput()
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out)
		}
		return 0, string(out)
	}
	if code, out := run("false"); code != 1 || !strings.Contains(out, `persona "it's \"x\"" is not defined here`) {
		t.Errorf("failing check: exit %d, %q; want 1 and the reason", code, out)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the agent ran after a failing check")
	}
	if code, out := run("true"); code != 0 || out != "" {
		t.Errorf("passing check: exit %d, %q", code, out)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Error("the agent didn't run after a passing check")
	}
}
