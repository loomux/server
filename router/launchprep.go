package router

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Loomux/server/credentials"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

// What launching an agent checks and prepares before it starts, shared by
// a pane's launch (launchAgent) and a one-shot run (runOneShot, LOOM-351).

// checkModeEarly refuses a target whose permission mode agentType can't
// honour (LOOM-301, StrictModes) before anything touches it; launchFlags
// checks it again on the row the launch is built from.
func (r *Router) checkModeEarly(ctx context.Context, ws *registry.Workspace, entry AgentType, agentType string) error {
	if !entry.Profile.StrictModes {
		return nil
	}
	target, err := r.store.GetTarget(ctx, ws.TargetID)
	if err != nil {
		return fmt.Errorf("router: dispatch: %w", err)
	}
	if err := entry.checkPermissionMode(target.PermissionMode); err != nil {
		return fmt.Errorf("router: dispatch: target %q: %s: %w", target.Name, agentType, err)
	}
	return nil
}

// checkPersonaEarly refuses a persona (LOOM-350) the workspace's target
// doesn't allow-list for agentType, or agentType can't take, before
// anything touches the target. The empty persona passes.
func (r *Router) checkPersonaEarly(ctx context.Context, ws *registry.Workspace, entry AgentType, agentType, persona string) error {
	if persona == "" {
		return nil
	}
	target, err := r.store.GetTarget(ctx, ws.TargetID)
	if err != nil {
		return fmt.Errorf("router: dispatch: %w", err)
	}
	_, err = personaLaunchArgs(target, entry, agentType, persona)
	return err
}

// agentPreflight probes the target for agentType's CLI, resolves its
// credentials, and checks it is signed in and its version: what a launch
// needs before a task exists. It returns the CLI's resolved path ("" when
// the agent type names no binary) and the secrets to inject.
func (r *Router) agentPreflight(ctx context.Context, ws *registry.Workspace, entry AgentType, agentType string) (
	resolvedPath string, secrets map[string]string, err error) {
	// Probe before anything else touches the target for this agent
	// (LOOM-71): an absent CLI becomes an install offer, not a session
	// that dies at once. The probe resolves the CLI's absolute path
	// (LOOM-79), which the version check and the launch then both use —
	// so the version checked is the version that runs, whatever PATH the
	// tmux session would have had.
	var probed *registry.TargetAgent
	var probedOn *registry.Target
	if entry.Binary != "" {
		target, err := r.store.GetTarget(ctx, ws.TargetID)
		if err != nil {
			return "", nil, fmt.Errorf("router: dispatch: %w", err)
		}
		rec, err := r.requireAgent(ctx, target, agentType)
		if err != nil {
			return "", nil, fmt.Errorf("router: dispatch: %w", err)
		}
		resolvedPath, probed, probedOn = rec.Path, rec, target
	}

	secrets, err = r.resolveSecrets(ctx, ws.ID, agentType)
	if err != nil {
		return "", nil, fmt.Errorf("router: dispatch: resolve credentials: %w", err)
	}
	// The CLI says it isn't signed in and the vault has no key to sign it
	// in with: a launch could only stop at its sign-in screen. Open its
	// sign-in for a person instead (LOOM-316).
	if probed != nil && entry.SignIn != nil && probed.AuthStatus == registry.AgentAuthLoggedOut &&
		!injectsAny(secrets, entry.SignIn.CredentialEnv) {
		return "", nil, r.signInRequired(ctx, probedOn, agentType, entry, probed)
	}

	if entry.VersionCheck != nil {
		vc := *entry.VersionCheck
		vc.Command = withResolvedBinary(vc.Command, entry.Binary, resolvedPath)
		if err := r.verifyAgentVersion(ctx, ws.ID, vc); err != nil {
			return "", nil, fmt.Errorf("router: dispatch: %w", err)
		}
	}
	return resolvedPath, secrets, nil
}

// agentEnv is the agent's environment file on the target, as
// writeAgentEnv left it: source (the launch command's start, which loads
// and deletes it), load (loads it and keeps it, for a check that must see
// the agent's environment) and remove (deletes it, for a launch that
// failed before sourcing it).
type agentEnv struct {
	source, load string
	remove       func()
}

// writeAgentEnv writes secrets to a file on the workspace's target that
// the launch command sources and deletes, never onto the command line
// (LOOM-113). No secrets: no file, empty prefixes and a no-op remove.
func (r *Router) writeAgentEnv(ctx context.Context, workspaceID, taskID string, secrets map[string]string) (agentEnv, error) {
	none := agentEnv{remove: func() {}}
	if len(secrets) == 0 {
		return none, nil
	}
	envFile, err := credentials.NewEnvFile(taskID, secrets)
	if err != nil {
		return none, fmt.Errorf("router: dispatch: %w", err)
	}
	exec, err := r.executorForWorkspace(ctx, workspaceID)
	if err != nil {
		return none, fmt.Errorf("router: dispatch: %w", err)
	}
	if out, err := exec.RunOnce(ctx, envFile.Write); err != nil {
		// Never wrapped: RunOnce's error quotes the script it ran, and
		// this one holds the secrets. The target's own first line of
		// output says what went wrong.
		msg := "router: dispatch: could not write the agent's environment on the target"
		if line, _, _ := strings.Cut(strings.TrimSpace(out), "\n"); line != "" {
			msg += ": " + line
		}
		// Its class and hint are kept (LOOM-85), its Detail isn't: ssh
		// also exits 255 when the remote command does, and then Detail
		// is the remote shell's stderr, which could echo the script.
		if u, ok := targets.AsUnreachable(err); ok {
			return none, fmt.Errorf("%s: %w", msg, &targets.UnreachableError{Host: u.Host, Failure: u.Failure})
		}
		if errors.Is(err, targets.ErrUnreachable) {
			return none, fmt.Errorf("%s: %w", msg, targets.ErrUnreachable)
		}
		return none, errors.New(msg)
	}
	return agentEnv{
		source: envFile.Source,
		load:   envFile.Load,
		remove: func() { _, _ = exec.RunOnce(context.WithoutCancel(ctx), envFile.Remove) },
	}, nil
}

// launchFlags reads the workspace's target again, as the launch is built,
// checks its permission mode again (StrictModes, LOOM-301), and returns
// it with the flags its pin (LOOM-307) and the persona
// (LOOM-350) add for agentType, the persona's first, and the pin. env is
// the agent's environment file, loaded for the persona's check. guard is
// the persona's check again, as a prefix for a pane's launch command to
// run where the agent starts (personaGuard); empty when there is none.
func (r *Router) launchFlags(ctx context.Context, workspaceID string, ws *registry.Workspace, entry AgentType,
	agentType, persona string, env agentEnv) (target *registry.Target, flags []string, pin registry.AgentArgs, guard string, err error) {
	target, err = r.store.GetTarget(ctx, ws.TargetID)
	if err != nil {
		return nil, nil, pin, "", fmt.Errorf("router: dispatch: %w", err)
	}
	// Checked again on the row the launch is built from: the mode may
	// have changed since checkModeEarly (LOOM-301).
	if err := entry.checkPermissionMode(target.PermissionMode); err != nil {
		return nil, nil, pin, "", fmt.Errorf("router: dispatch: target %q: %s: %w", target.Name, agentType, err)
	}
	// The target's pin for this agent type (LOOM-307), read with the
	// permission mode from the same row. One the CLI can't take fails
	// the launch: running on the account's defaults is what it prevents.
	pin = target.AgentArgs[agentType]
	pinned, err := entry.pinnedArgs(agentType, pin)
	if err != nil {
		return nil, nil, pin, "", fmt.Errorf("router: dispatch: target %q pins agent_args[%q]: %w", target.Name, agentType, err)
	}
	// The persona's flags go before the pin's (LOOM-350): both CLIs let
	// an explicit model or effort flag override the persona's own, so a
	// target's pin holds whatever persona runs. Rechecked on the row just
	// read, in case the allow-list changed since checkPersonaEarly.
	personaArgs, err := personaLaunchArgs(target, entry, agentType, persona)
	if err != nil {
		return nil, nil, pin, "", err
	}
	if persona != "" && entry.Persona.Check != nil {
		// Checked in the environment the agent starts in: a credential
		// can set CODEX_HOME (review of #607).
		if err := r.checkPersonaDefined(ctx, workspaceID, target, agentType, persona, env.load+entry.Persona.Check(persona)); err != nil {
			return nil, nil, pin, "", err
		}
		// And again in the pane, just before the agent starts: the pane
		// inherits the tmux server's environment, which a fresh shell
		// doesn't see (review of #607, round 3).
		guard = personaGuard(persona, entry.Persona.Check(persona))
	}
	return target, append(personaArgs, pinned...), pin, guard, nil
}
