package router

import (
	"fmt"
	"sort"
)

// LaunchProfile is how an agent-type's CLI is started unattended
// (LOOM-78): what it may do without asking, whether its workspace is
// pre-trusted, and how the first turn's message reaches it. The
// production defaults live with each adapter in package agents, where
// every flag is documented with what it permits. Operators override them
// with ApplyProfileOverrides (app: LOOMUX_AGENT_PROFILES). Per-target
// policy is a later step (LOOM-89).
type LaunchProfile struct {
	// PermissionArgs set the agent's permission and sandbox posture
	// (e.g. claude --permission-mode acceptEdits). Empty means the CLI's
	// own default, which for an interactive CLI usually means asking a
	// human before acting.
	PermissionArgs []string
	// TrustArgs, if set, returns arguments that mark workspaceDir as
	// trusted for this launch only, so the CLI doesn't stop at a "do you
	// trust this folder?" dialog. Must not persist anything on the
	// target. nil means the CLI has no per-launch way to do this.
	TrustArgs func(workspaceDir string) []string
	// TrustCommand, if set, returns a shell command that marks exactly
	// workspaceDir as trusted in the agent's own config on the target. It
	// runs before every launch, for a CLI with no per-launch way to do it
	// (Claude Code). It persists, so it must trust only that one path:
	// never a global "trust all" (user decision 2026-10-04). The one other
	// thing it may write is that the CLI's first-run screen is done, which
	// is per user, not per path (approved 2026-12-24).
	TrustCommand func(workspaceDir string) string
	// PermissionModes maps each registry.PermissionMode* name to this
	// CLI's flags for it, so a target can pick one (Target.PermissionMode).
	// A mode missing here falls back to PermissionArgs, unless
	// StrictModes.
	PermissionModes map[string][]string
	// StrictModes refuses to launch on a target whose permission mode
	// PermissionModes doesn't list (LOOM-301), instead of falling back to
	// PermissionArgs: for a CLI with no flags for the stricter modes,
	// whose default would be looser than the target asks for.
	StrictModes bool
	// PromptAsArg passes a fresh task's first message as a trailing
	// positional argument (after "--") instead of typing it into the
	// pane with send-keys, which races the TUI's startup and can be
	// swallowed by a startup dialog. Later turns still use send-keys:
	// the previous turn's completion signal shows the agent is ready.
	//
	// The message then sits in the agent process's argv, which other
	// users of a shared target can read (ps, /proc/<pid>/cmdline).
	PromptAsArg bool
	// PromptFlag, with PromptAsArg, is the flag that takes the first
	// message ("--prompt"), passed as one word "--prompt=<message>", for
	// a CLI whose positional argument is something else (opencode's is
	// the directory to start in). Empty: "--" and the message.
	PromptFlag string
}

// ProfileOverride replaces parts of an agent-type's LaunchProfile. A nil
// field keeps the default; a non-nil one replaces it (so an empty
// PermissionArgs slice means "no permission flags at all").
type ProfileOverride struct {
	PermissionArgs *[]string `json:"permission_args,omitempty"`
	// PreTrust false drops the profile's TrustArgs and TrustCommand. true
	// keeps them; it can't add a trust mechanism to a CLI that has none.
	PreTrust    *bool `json:"pre_trust,omitempty"`
	PromptAsArg *bool `json:"prompt_as_arg,omitempty"`
}

// ApplyProfileOverrides applies overrides (keyed by agent-type name) to
// r in place. An override for an unregistered agent-type is an error, so
// a typo can't silently leave the default posture in force.
func (r AgentTypeRegistry) ApplyProfileOverrides(overrides map[string]ProfileOverride) error {
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		at, ok := r[name]
		if !ok || name == "" {
			return fmt.Errorf("router: launch profile override for unknown agent type %q", name)
		}
		o := overrides[name]
		if o.PermissionArgs != nil {
			at.Profile.PermissionArgs = append([]string{}, (*o.PermissionArgs)...)
		}
		if o.PreTrust != nil && !*o.PreTrust {
			at.Profile.TrustArgs = nil
			at.Profile.TrustCommand = nil
		}
		if o.PromptAsArg != nil {
			at.Profile.PromptAsArg = *o.PromptAsArg
		}
		r[name] = at
	}
	return nil
}
