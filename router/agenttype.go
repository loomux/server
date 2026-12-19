// Package router wires the workspace registry, orchestrator, completion
// detection, and credential vault together into the dispatch pipeline
// (design spec §2, §6): given an incoming chat message, decide which
// workspace to use (or provision a new one), launch or provision via
// the orchestrator, and relay the result back. See router/README.md.
package router

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/registry"
)

// AgentType is a full registered agent-type entry (design spec §6:
// "each registered agent-type supplies a launch command template and a
// completion-detection adapter"). It composes completion.AgentConfig
// (LOOM-6's completion-detection half) rather than duplicating its
// fields, so an agent-type's tier/timeout has exactly one source of
// truth.
type AgentType struct {
	completion.AgentConfig
	// LaunchTemplate is the already-runnable command that starts this
	// agent-type's CLI (e.g. "claude"). A literal string, not a
	// templating DSL with substitutable placeholders — nothing in this
	// package needs per-launch parameterization inside the command
	// itself (the workspace directory is handled separately by
	// NewSession's own dir parameter; credentials are prefixed
	// separately via credentials.ShellEnvPrefix, not templated in).
	LaunchTemplate string
	// VersionCheck, if set, is run before every launch of this
	// agent-type (design spec §10 axis 3). nil means no check is
	// enforced.
	VersionCheck *VersionCheck
	// StartupArgs are extra CLI arguments, appended after LaunchTemplate
	// on every launch, that configure how the CLI starts but are neither
	// permission posture nor a completion hook — e.g. codex's
	// -c check_for_update_on_startup=false, which keeps a pinned CLI from
	// stopping at its self-update menu (LOOM-260). Like
	// CompletionHookArgs they are scoped to the launched process: nothing
	// is written to the target's own agent config, which on a shared host
	// belongs to someone else. Each element is shell-quoted as one word.
	StartupArgs []string
	// CompletionHookArgs are extra CLI arguments, appended after
	// LaunchTemplate on every launch, that make the agent CLI itself
	// touch $LOOMUX_MARKER_PATH when a turn finishes (LOOM-75) — e.g.
	// claude's --settings carrying a Stop hook, codex's -c notify=…. They
	// are scoped to the one launched process: nothing is written to the
	// target's own agent config, which on a shared host belongs to
	// someone else. Each element is shell-quoted as one word. Empty means
	// the agent signals some other way (or, for TierIdle, not at all).
	CompletionHookArgs []string
	// LastMessageKey names the field of the completion hook's saved
	// payload (completion.ReplyPath) that holds the turn's final message
	// (LOOM-91): what is relayed, when present, instead of the pane's
	// screen. Empty means the pane is always captured.
	LastMessageKey string
	// LaunchArgs, if set, is how the CLI takes the model and effort a
	// target pins (LOOM-307). nil: a pin for this agent type fails the
	// launch rather than run unpinned.
	LaunchArgs *LaunchArgs
	// Persona, if set, is how the CLI is launched as a persona a dispatch
	// names (LOOM-350). nil: a dispatch naming one fails the launch rather
	// than run without it.
	Persona *PersonaArgs
	// OneShot, if set, is how the CLI runs one prompt headless (LOOM-351).
	// nil: the agent type can't run a one-shot.
	OneShot *OneShotArgs
	// Profile is how the CLI is started unattended: permission/sandbox
	// flags, workspace pre-trust, first prompt as an argument (LOOM-78).
	// The zero value adds nothing to the command.
	Profile LaunchProfile
	// Binary is the agent CLI's executable name. When set, the target is
	// probed for it (`command -v`) before every fresh launch and before a
	// workspace is provisioned for it, and the result is recorded per
	// target (LOOM-71). Empty means the agent-type is never probed.
	Binary string
	// AuthCheck, if set, is how the probe asks the CLI whether it is
	// signed in (LOOM-86). Only meaningful with Binary.
	AuthCheck *AuthCheck
	// SignIn, if set, is how a person signs the CLI in (LOOM-316): the
	// command Loomux opens in a tmux session for them to attach to. Only
	// meaningful with Binary.
	SignIn *SignIn
	// Description is one line telling the routing model what this agent
	// is and when to choose it (LOOM-88), by the name a user would use.
	Description string
	// InterruptKeys are the keys (tmux names) that stop the agent's
	// current work without exiting it — sent when a turn times out
	// (LOOM-117), so a failed turn's agent doesn't carry on unsupervised.
	// Empty means it isn't interrupted.
	InterruptKeys []string
	// Install, if set, is how to put the CLI on a target that lacks it —
	// offered to the user, and run only on their explicit confirmation.
	Install *AgentInstall
	// LaunchSetup, if set, is a fixed POSIX shell script the pane runs
	// just before the CLI, in the same process environment (LOOM-301):
	// the launch becomes `sh -c LaunchSetup loomux-launch <cli> <args…>`,
	// and the script ends by exec'ing "$@". It sees the LOOMUX_* env vars
	// and can export more for the CLI. For a CLI whose completion hook
	// can't be passed on its command line (opencode loads plugins only
	// from files). Like CompletionHookArgs it must not change the
	// target's own agent config. A script that can't set up the hook
	// must exit non-zero rather than exec the CLI without it: the pane's
	// exit fails the turn at once, where a CLI with no hook would only
	// time out. Empty means the CLI is run directly.
	LaunchSetup string
	// OptionKeys, if set, are the keys that move a prompt's cursor to the
	// previous and next option, for prompt a (LOOM-301: opencode lays its
	// permission choices out in a row). nil means Up and Down.
	OptionKeys func(a *registry.Attention) (prev, next string)
	// PromptLabels, if set, are how this agent's prompts name the options
	// an answer picks (LOOM-301). nil means Claude Code's and Codex's:
	// "Yes", "No", "Type something".
	PromptLabels *PromptLabels
}

// PromptLabels are the option labels, as lower-cased prefixes, that an
// answer to a prompt picks: Approve for "yes", Deny for "no", OwnWords
// for the option that takes the user's own words. Each list is tried in
// order: an option with the first prefix wins over one with the second.
type PromptLabels struct {
	Approve, Deny, OwnWords []string
}

// launchSetupName is $0 of a LaunchSetup script: what ps shows for the
// shell until it execs the CLI.
const launchSetupName = "loomux-launch"

// withLaunchSetup wraps launch, an already shell-quoted CLI invocation,
// in the agent type's LaunchSetup script, if it has one.
func (at AgentType) withLaunchSetup(launch string) string {
	if at.LaunchSetup == "" {
		return launch
	}
	return "sh -c " + shellQuote(at.LaunchSetup) + " " + launchSetupName + " " + launch
}

// answerStyle is how this agent's prompt a is answered: the keys that
// move its cursor and the labels an answer picks.
func (at AgentType) answerStyle(a *registry.Attention) answerStyle {
	style := defaultAnswerStyle
	if at.OptionKeys != nil {
		if prev, next := at.OptionKeys(a); prev != "" && next != "" {
			style.prev, style.next = prev, next
		}
	}
	if at.PromptLabels != nil {
		style.labels = *at.PromptLabels
	}
	return style
}

// ErrPermissionModeUnsupported: the target's permission mode is one the
// agent type has no flags for (LOOM-301), so it isn't launched there
// rather than run with a looser posture than the target asks for.
var ErrPermissionModeUnsupported = errors.New("permission mode not supported")

// checkPermissionMode reports whether the agent type can run under a
// target's permission mode: with StrictModes, only a mode its
// PermissionModes lists (or none) can; otherwise every mode can, a
// missing one using PermissionArgs.
func (at AgentType) checkPermissionMode(mode string) error {
	if mode == "" || !at.Profile.StrictModes {
		return nil
	}
	if _, ok := at.Profile.PermissionModes[mode]; !ok {
		return fmt.Errorf("%w: %q", ErrPermissionModeUnsupported, mode)
	}
	return nil
}

// AuthCheck asks an agent CLI whether it is signed in (LOOM-86): the
// probe runs the resolved binary with Args and matches what it prints.
// LoggedOut is tried first, since "not logged in" usually contains
// "logged in"; output neither matches records registry.AgentAuthUnknown.
type AuthCheck struct {
	Args      []string
	LoggedIn  *regexp.Regexp
	LoggedOut *regexp.Regexp
	// Details, if set, reads how the CLI is signed in out of the same
	// output (LOOM-316). It must pick named fields only, never the
	// account's email, organisation or a key fragment; the probe further
	// keeps a method or plan only if it is a short word (authWord).
	Details func(output string) AuthDetails
}

// AuthDetails is what an auth check says about how the CLI is signed in
// (LOOM-316). Any field may be empty.
type AuthDetails struct {
	// Method is how it is signed in, as the CLI names it ("claude.ai",
	// "api_key", "chatgpt").
	Method string
	// Plan is the subscription the account is on ("max", "pro").
	Plan string
	// ExpiresAt is when the sign-in ends; zero when the CLI doesn't say.
	ExpiresAt time.Time
}

// SignIn is how a person signs an agent CLI in (LOOM-316). Its fields
// are fixed configuration: no caller or model supplies or alters them.
type SignIn struct {
	// Args are run with the probed binary in the sign-in session: the
	// CLI's own login command ("auth login", "login --device-auth").
	Args []string
	// CredentialEnv are the environment variables that sign the CLI in
	// without a login (an API key). A launch that would inject one of
	// them from the vault is not stopped for a signed-out CLI.
	CredentialEnv []string
	// LoginURLs are the shapes the CLI's login URL takes (LOOM-317). Only
	// an https URL matching one of them is returned as the login URL; none
	// listed means none is ever returned, so a documentation link, or any
	// other link the pane shows, can't pass for the login.
	LoginURLs []LoginURL
}

// LoginURL is one shape of a CLI's login URL: its exact host and path,
// and the query parameters the flow always carries (an OAuth authorize
// URL's client_id, state, PKCE challenge). A URL missing one of them is
// not the login, or not printed in full yet.
type LoginURL struct {
	Host   string
	Path   string
	Params []string
}

// Status classifies what the auth command printed.
func (c *AuthCheck) Status(output string) string {
	switch {
	case c.LoggedOut != nil && c.LoggedOut.MatchString(output):
		return registry.AgentAuthLoggedOut
	case c.LoggedIn != nil && c.LoggedIn.MatchString(output):
		return registry.AgentAuthLoggedIn
	}
	return registry.AgentAuthUnknown
}

// AgentInstall is an agent-type's install recipe (LOOM-71). Both fields
// are fixed configuration: the routing model never supplies or alters
// either, so what an install confirmation runs is exactly what the offer
// showed.
type AgentInstall struct {
	// Command installs the CLI. It runs verbatim on the target as a
	// tracked command task (registry.TaskKindCommand).
	Command string
	// Login is the human step the CLI needs after installing before it
	// can run unattended (e.g. "run `codex login` on the target"), told
	// to the user alongside the offer and again after a successful
	// install. Loomux never performs it.
	Login string
}

// AgentTypeRegistry maps agent-type name to its AgentType entry. An
// entry keyed by the empty string configures completion detection for
// every shell-kind task (provisioning), since registry.Task.AgentType is
// always "" for those and completion.Detector looks tasks up by exactly
// that field — the only way to reach shell tasks through this
// mechanism.
type AgentTypeRegistry map[string]AgentType

// CompletionConfig projects this registry into the narrower
// completion.Config shape completion.NewDetector needs. Always derived
// from the registry, never hand-maintained separately.
func (r AgentTypeRegistry) CompletionConfig() completion.Config {
	cfg := make(completion.Config, len(r))
	for name, at := range r {
		cfg[name] = at.AgentConfig
	}
	return cfg
}

// Get returns the full AgentType entry for agentType, or an error if it
// isn't registered.
func (r AgentTypeRegistry) Get(agentType string) (AgentType, error) {
	at, ok := r[agentType]
	if !ok {
		return AgentType{}, fmt.Errorf("%w %q", ErrUnknownAgentType, agentType)
	}
	return at, nil
}

// LaunchCommand returns the resolved launch command for agentType, or
// an error if it isn't registered.
func (r AgentTypeRegistry) LaunchCommand(agentType string) (string, error) {
	at, err := r.Get(agentType)
	if err != nil {
		return "", err
	}
	return at.LaunchTemplate, nil
}

// permissionArgs are the profile's flags for mode (a target's
// PermissionMode), or its default PermissionArgs when mode is empty or
// the profile has no flags for it.
func (at AgentType) permissionArgs(mode string) []string {
	if args, ok := at.Profile.PermissionModes[mode]; ok && mode != "" {
		return args
	}
	return at.Profile.PermissionArgs
}

// launchCommand is the agent CLI invocation launchAgent runs (before any
// env prefix), each argument shell-quoted: LaunchTemplate, the profile's
// permission args, the target's pinned args (pinnedArgs, LOOM-307), its
// trust args for workspaceDir, StartupArgs,
// CompletionHookArgs, then — when the profile passes the first prompt as
// an argument and there is one — "--" and the prompt, or the profile's
// PromptFlag=prompt. "--" keeps a message that starts with "-" from
// being read as a flag.
func (at AgentType) launchCommand(workspaceDir, prompt, permissionMode string, pinned []string) string {
	args := append([]string{}, at.permissionArgs(permissionMode)...)
	args = append(args, pinned...)
	if at.Profile.TrustArgs != nil {
		args = append(args, at.Profile.TrustArgs(workspaceDir)...)
	}
	args = append(args, at.StartupArgs...)
	args = append(args, at.CompletionHookArgs...)
	if at.Profile.PromptAsArg && prompt != "" {
		if at.Profile.PromptFlag != "" {
			// One word, "--prompt=<message>": a message that starts with
			// "-" stays the flag's value.
			args = append(args, at.Profile.PromptFlag+"="+prompt)
		} else {
			args = append(args, "--", prompt)
		}
	}

	var b strings.Builder
	b.WriteString(at.LaunchTemplate)
	for _, arg := range args {
		b.WriteByte(' ')
		b.WriteString(shellQuote(arg))
	}
	return b.String()
}
