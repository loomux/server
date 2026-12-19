package router

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Loomux/server/registry"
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

// targetErrStore fails every GetTarget with err.
type targetErrStore struct {
	registry.Store
	err error
}

func (s targetErrStore) GetTarget(context.Context, string) (*registry.Target, error) {
	return nil, s.err
}

// An allow-list that can't be read refuses (review of #607, round 3): a
// confirmed offer with a persona is denied, and a provision_workspace
// turn's persona check fails, when the target can't be read. A target
// that doesn't exist is left to provisioning, which refuses it.
func TestPersonaPrechecks_FailClosedOnTargetErrors(t *testing.T) {
	reg := AgentTypeRegistry{"codex": AgentType{Persona: &PersonaArgs{Args: func(n string) []string { return []string{"--profile", n} }}}}
	transient := errors.New("database is locked")
	r := &Router{store: targetErrStore{err: transient}, agentTypes: reg}
	ctx := withLaunchRequest(context.Background(), launchRequest{persona: "reviewer"})

	for _, kind := range []pendingKind{pendingInstallAgent, pendingCloneRemote} {
		p := pendingInstall{kind: kind, agentType: "codex", targetID: "t1", launch: launchRequest{persona: "reviewer"}}
		if err := r.offerPersonaRefusal(ctx, p); !errors.Is(err, transient) {
			t.Errorf("offerPersonaRefusal(kind %d) = %v, want the lookup error", kind, err)
		}
	}
	// No persona, or an offer that launches no agent: nothing to check.
	if err := r.offerPersonaRefusal(ctx, pendingInstall{kind: pendingInstallAgent, agentType: "codex", targetID: "t1"}); err != nil {
		t.Errorf("offer without a persona = %v, want nil", err)
	}
	if err := r.offerPersonaRefusal(ctx, pendingInstall{kind: pendingRunCommand, targetID: "t1", launch: launchRequest{persona: "reviewer"}}); err != nil {
		t.Errorf("run-command offer = %v, want nil", err)
	}

	d := Decision{Action: ActionProvisionWorkspace, AgentType: "codex", NewWorkspace: ProvisionSpec{TargetID: "t1"}}
	if _, err := r.checkPersonaBeforeProvision(ctx, "conv-1", d); !errors.Is(err, transient) {
		t.Errorf("checkPersonaBeforeProvision (transient) = %v, want the lookup error", err)
	}
	r.store = targetErrStore{err: registry.ErrNotFound}
	if _, err := r.checkPersonaBeforeProvision(ctx, "conv-1", d); err != nil {
		t.Errorf("checkPersonaBeforeProvision (no such target) = %v, want it left to provisioning", err)
	}
}
