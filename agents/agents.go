// Package agents holds the agent-type adapters: what Loomux knows about
// launching each supported agent CLI (design spec §6 — "each registered
// agent-type supplies a launch command template and a
// completion-detection adapter"). app.DefaultAgentTypes registers these;
// router only ever sees the resulting router.AgentType values.
//
// Everything an adapter needs on the target is passed per launch — CLI
// flags and the LOOMUX_* env vars router.launchAgent sets — never by
// editing the target's own agent config (~/.claude/settings.json,
// ~/.codex/config.toml). Targets can be shared work hosts whose agent
// config belongs to their user (LOOM-75). The one exception is the two
// keys in ~/.claude.json that claudeTrustScript sets.
package agents

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

// markerHook is the shell snippet both adapters' completion hooks run:
// create the marker's directory if it's gone (router creates it 0700
// before launch; umask 077 keeps a re-created one private too), save the
// turn's payload — what saveReply prints — beside the marker
// (completion.ReplyPath, LOOM-91), then touch the marker. The payload is
// written whole before it is renamed into place, and before the marker
// exists, so whoever sees the marker sees the finished payload; a payload
// that can't be saved still leaves the marker. A no-op when
// LOOMUX_MARKER_PATH is unset, so the hook is harmless in any process
// that inherits it without being a Loomux task.
func markerHook(saveReply string) string {
	return `[ -z "$LOOMUX_MARKER_PATH" ] || { umask 077 && mkdir -p "$(dirname "$LOOMUX_MARKER_PATH")" && ` +
		`{ { ` + saveReply + ` > "$LOOMUX_MARKER_PATH.reply.tmp" && ` +
		`mv -f "$LOOMUX_MARKER_PATH.reply.tmp" "$LOOMUX_MARKER_PATH.reply"; }; touch "$LOOMUX_MARKER_PATH"; }; }`
}

// The version check and the launch both run against the absolute path
// probed for Binary on the target (LOOM-71/79), so a CLI that's only in
// ~/.local/bin (claude on workhost) is still found.
//
// Minimum CLI versions: the oldest releases these launch flags were
// verified against (2026-10-02, a real turn each, marker written on
// completion). Older releases may well work, but launch refuses them
// rather than risk a turn whose hook silently never fires — the marker
// wait would then hang. Raise or lower these only after verifying.
const (
	claudeCodeMinVersion = "2.1.0"
	codexMinVersion      = "0.150.0"
)

// ClaudeCode is the "claude-code" agent-type: Claude Code's interactive
// CLI, completion via a Stop hook.
//
// The hook is passed with --settings, which Claude Code layers on top of
// the user's own settings files for this process only; hooks from all
// layers run, so the user's own hooks keep working and their files are
// never touched. Stop fires once per finished turn, which is exactly the
// TierMarker signal.
func ClaudeCode() router.AgentType {
	return router.AgentType{
		AgentConfig:    completion.AgentConfig{Tier: completion.TierMarker, DetectPrompt: DetectPrompt, DetectCompaction: DetectCompaction},
		LaunchTemplate: "claude",
		Binary:         "claude",
		// `claude auth status` prints JSON with "loggedIn" (LOOM-86).
		AuthCheck: &router.AuthCheck{
			Args:      []string{"auth", "status"},
			LoggedIn:  regexp.MustCompile(`"loggedIn":\s*true`),
			LoggedOut: regexp.MustCompile(`"loggedIn":\s*false`),
			Details:   claudeAuthDetails,
		},
		// `claude auth login` goes straight to the sign-in: it prints the
		// URL and waits for the code to be pasted, so it works from a
		// headless target (LOOM-316). An API key or long-lived token in
		// the vault signs it in without one.
		SignIn: &router.SignIn{
			Args:          []string{"auth", "login"},
			CredentialEnv: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"},
			// Claude Code 2.1.332's OAuth authorize URLs are claude.com's
			// /cai/oauth/authorize (the Claude subscription) and
			// platform.claude.com's /oauth/authorize (the Console); earlier
			// releases used claude.ai and console.anthropic.com. Each is a
			// PKCE authorization-code request.
			LoginURLs: claudeLoginURLs,
		},
		LastMessageKey: "last_assistant_message",
		InterruptKeys:  []string{"Escape"},
		Description: `Anthropic's Claude Code CLI ("claude"). A general coding agent: reads, edits and runs code ` +
			`in the workspace. The default when the user doesn't name an agent.`,
		CompletionHookArgs: []string{"--settings", claudeStopHookSettings()},
		// A target's pinned model and effort (LOOM-307), for this
		// process only. Levels from Claude Code 2.1.329's --help.
		LaunchArgs: &router.LaunchArgs{
			Model:   func(m string) []string { return []string{"--model", m} },
			Effort:  func(e string) []string { return []string{"--effort", e} },
			Efforts: []string{"low", "medium", "high", "xhigh", "max"},
		},
		// A persona a dispatch names (LOOM-350) is a Claude Code agent,
		// defined on the target (~/.claude/agents, the project's
		// .claude/agents, a plugin). Claude Code exits 1 on an unknown
		// --agent, interactive or -p (2.1.351, checked 2026-12-18), so no
		// separate check. An explicit --model or --effort (a target's
		// pin) overrides the agent's own model (checked: --agent with a
		// haiku agent and --model sonnet ran sonnet).
		Persona: &router.PersonaArgs{
			Args: func(name string) []string { return []string{"--agent", name} },
		},
		// A one-shot (LOOM-351): `claude -p` reads its prompt from stdin
		// when given none (checked 2026-12-18, 2.1.351), prints the reply on
		// stdout and exits; it skips the folder-trust dialog by design (2.1.351
		// --help), so no pre-trust. The permission modes are the pane's:
		// in -p nobody can approve, so what a mode would ask about is
		// refused instead.
		OneShot: &router.OneShotArgs{
			Args:           []string{"-p", "--output-format", "text"},
			PermissionArgs: []string{"--permission-mode", "auto"},
			PermissionModes: map[string][]string{
				registry.PermissionModeAuto:        {"--permission-mode", "auto"},
				registry.PermissionModeAcceptEdits: {"--permission-mode", "acceptEdits"},
				registry.PermissionModeManual:      {"--permission-mode", "manual"},
			},
		},
		Profile: router.LaunchProfile{
			// auto: Claude Code's classifier-gated automatic mode — routine
			// edits and commands go ahead, risky ones still stop for
			// approval (which Loomux surfaces as needs-attention). Never
			// bypassPermissions (user decision 2026-10-04). A target can
			// pick another mode (registry.Target.PermissionMode).
			PermissionArgs: []string{"--permission-mode", "auto"},
			PermissionModes: map[string][]string{
				registry.PermissionModeAuto:        {"--permission-mode", "auto"},
				registry.PermissionModeAcceptEdits: {"--permission-mode", "acceptEdits"},
				registry.PermissionModeManual:      {"--permission-mode", "manual"},
			},
			// Claude Code has no per-launch way to trust a folder: trust
			// lives in ~/.claude.json. Before each launch Loomux marks that
			// one workspace path trusted there (approved 2026-10-04 for this
			// narrow purpose; never a global trust), and the first-run
			// screen done (see claudeTrustScript).
			TrustCommand: claudeTrustCommand,
			PromptAsArg:  true,
		},
		VersionCheck: &router.VersionCheck{
			Command:  "claude --version",
			Parse:    router.ExtractDottedVersion,
			Min:      claudeCodeMinVersion,
			Requires: "completion hooks (--settings Stop hook)",
		},
		Install: &router.AgentInstall{
			// Anthropic's native installer: puts claude in ~/.local/bin,
			// no Node.js needed.
			Command: "curl -fsSL https://claude.ai/install.sh | bash",
			Login: "attach to the target and run `claude` once to complete its /login, or store an " +
				"ANTHROPIC_API_KEY credential for the claude-code agent type",
		},
	}
}

func claudeStopHookSettings() string {
	type hook struct {
		Type    string `json:"type"`
		Command string `json:"command"`
	}
	type matcher struct {
		Hooks []hook `json:"hooks"`
	}
	settings := map[string]map[string][]matcher{
		// The Stop hook's stdin is its JSON payload.
		"hooks": {"Stop": {{Hooks: []hook{{Type: "command", Command: markerHook("cat")}}}}},
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // keep "&&" readable in ps/tmux output
	if err := enc.Encode(settings); err != nil {
		panic(err) // static data; cannot fail
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// Codex is the "codex" agent-type: OpenAI's Codex interactive CLI,
// completion via its notify program.
//
// Codex runs the notify argv after each event with the event JSON
// appended as the last argument; the script touches the marker only for
// agent-turn-complete. The -c override applies to this process only —
// but it replaces, for this process, any notify the user configured
// themselves (Codex has one notify program, not a list).
func Codex() router.AgentType {
	return router.AgentType{
		AgentConfig:    completion.AgentConfig{Tier: completion.TierMarker, DetectPrompt: DetectPrompt},
		LaunchTemplate: "codex",
		Binary:         "codex",
		// `codex login status`: "Logged in using …" or "Not logged in".
		AuthCheck: &router.AuthCheck{
			Args:      []string{"login", "status"},
			LoggedIn:  regexp.MustCompile(`(?im)^\s*logged in\b`),
			LoggedOut: regexp.MustCompile(`(?i)\bnot logged in\b`),
			Details:   codexAuthDetails,
		},
		// --device-auth: a code to enter at a URL on any device, where the
		// default browser flow needs its callback on the target's own
		// localhost:1455, which a remote target's browser can't reach
		// (LOOM-316). An account without device codes enabled gets an
		// error, and the shell the session drops to can run plain
		// `codex login`, or `codex login --with-api-key`, instead.
		//
		// No CredentialEnv: Codex's TUI doesn't sign in from the
		// environment. With only OPENAI_API_KEY set, Codex 0.163.0 still
		// opens at "Sign in with ChatGPT" and `codex login status` says
		// "Not logged in" (checked 2026-11-20); an API key has to be given
		// to `codex login --with-api-key`.
		SignIn: &router.SignIn{
			Args: []string{"login", "--device-auth"},
			// The device page is the issuer's /codex/device (Codex 0.163.0);
			// the code to enter is shown beside it, not in the URL.
			LoginURLs: []router.LoginURL{{Host: "auth.openai.com", Path: "/codex/device"}},
		},
		LastMessageKey: "last-assistant-message",
		InterruptKeys:  []string{"Escape"},
		Description:    `OpenAI's Codex CLI ("codex"). A coding agent; choose it when the user asks for Codex or OpenAI.`,
		// Codex's TUI offers a self-update at startup when a newer release
		// exists; the menu offers `curl … | sh` and blocks the session
		// until answered (LOOM-260). The pinned CLI's top-level
		// `check_for_update_on_startup` key turns it off (Codex 0.162.0,
		// codex-rs/config/src/config_toml.rs; -c values are TOML, see
		// codex-rs/utils/cli/src/config_override.rs). Passed per launch,
		// so nothing is written to ~/.codex/config.toml.
		StartupArgs:        []string{"-c", "check_for_update_on_startup=false"},
		CompletionHookArgs: []string{"-c", "notify=" + tomlStringArray(codexNotifyArgv())},
		// A target's pinned model and effort (LOOM-307), for this
		// process only: -m, and the model_reasoning_effort key as a TOML
		// string (-c parses TOML). Levels Codex has taken since
		// 0.150.0's floor; 0.163.0's binary also names none, max and
		// ultra, unverified here, so not offered yet.
		LaunchArgs: &router.LaunchArgs{
			Model:   func(m string) []string { return []string{"-m", m} },
			Effort:  func(e string) []string { return []string{"-c", "model_reasoning_effort=" + tomlString(e)} },
			Efforts: []string{"minimal", "low", "medium", "high", "xhigh"},
		},
		// A persona a dispatch names (LOOM-350) is a Codex profile:
		// --profile <name> layers $CODEX_HOME/<name>.config.toml over the
		// user's config (Codex 0.163.0). Codex starts on its defaults when
		// that file is missing (checked 2026-12-18), so the launch checks
		// it exists first. -m and -c (a target's pin) override the
		// profile's model and effort (checked against 0.163.0's header).
		Persona: &router.PersonaArgs{
			Args:  func(name string) []string { return []string{"--profile", name} },
			Check: codexProfileCheck,
		},
		// A one-shot (LOOM-351): `codex exec` prints the final message on
		// stdout, its progress on stderr. It takes a sandbox but no
		// approval policy (0.163.0): the pane's modes map to the sandbox
		// alone. --skip-git-repo-check: a workspace needn't be a git repo.
		// "-": the prompt is on stdin.
		// --color never: plain text for the task's output.
		OneShot: &router.OneShotArgs{
			Args:           []string{"exec", "--skip-git-repo-check", "--color", "never"},
			StdinArgs:      []string{"-"},
			PermissionArgs: []string{"--sandbox", "workspace-write"},
			PermissionModes: map[string][]string{
				registry.PermissionModeAuto:        {"--sandbox", "workspace-write"},
				registry.PermissionModeAcceptEdits: {"--sandbox", "workspace-write"},
				registry.PermissionModeManual:      {"--sandbox", "read-only"},
			},
		},
		Profile: router.LaunchProfile{
			// workspace-write: commands run in Codex's sandbox and can
			// write inside the workspace (and temp dirs), with no network.
			// on-request: the model asks before anything that needs to
			// leave the sandbox.
			// This pair is Codex's automatic mode (what --full-auto sets),
			// the nearest equivalent of Claude Code's auto.
			PermissionArgs: []string{"--ask-for-approval", "on-request", "--sandbox", "workspace-write"},
			PermissionModes: map[string][]string{
				registry.PermissionModeAuto:        {"--ask-for-approval", "on-request", "--sandbox", "workspace-write"},
				registry.PermissionModeAcceptEdits: {"--ask-for-approval", "untrusted", "--sandbox", "workspace-write"},
				registry.PermissionModeManual:      {"--ask-for-approval", "untrusted", "--sandbox", "read-only"},
			},
			TrustArgs:   codexTrustArgs,
			PromptAsArg: true,
		},
		VersionCheck: &router.VersionCheck{
			Command:  "codex --version",
			Parse:    router.ExtractDottedVersion,
			Min:      codexMinVersion,
			Requires: "completion hooks (-c notify)",
		},
		Install: &router.AgentInstall{
			// Needs Node.js and npm on the target; on a target without
			// them the install fails and its output says so.
			Command: "npm install -g @openai/codex",
			Login: "attach to the target and run `codex login` (or `codex login --with-api-key` with an API key on " +
				"its stdin); Codex doesn't sign in from an OPENAI_API_KEY in its environment",
		},
	}
}

func codexNotifyArgv() []string {
	// sh -c SCRIPT NAME EVENT: NAME becomes $0, Codex's event JSON $1.
	script := `case "$1" in *'"agent-turn-complete"'*) ` + markerHook(`printf '%s' "$1"`) + ` ;; esac`
	return []string{"sh", "-c", script, "loomux-notify"}
}

// codexTrustArgs marks dir as a trusted project for this process only,
// so Codex skips its "do you trust this directory?" screen (which it
// shows even with explicit approval and sandbox flags). It's an inline
// table rather than the dotted key projects."<dir>".trust_level because
// -c splits dotted keys on every ".", including dots inside the path.
// For this process, it replaces the user's [projects] table. Nothing
// is written to ~/.codex/config.toml.
// claudeTrustScript sets projects[<realpath of argv[1]>].hasTrustDialogAccepted
// in ~/.claude.json, and hasCompletedOnboarding: `claude auth login`,
// Loomux's sign-in, leaves that unset, and on a machine where nobody has
// opened Claude Code yet the launch would stop at the first-run screen
// (the theme) instead of taking its prompt. It keeps every other key,
// writing atomically and keeping the file's mode. Python 3 because the
// target may have neither jq nor Node (Claude Code's native install
// brings no Node).
const claudeTrustScript = `import json, os, sys, tempfile
p = os.path.expanduser("~/.claude.json")
d = {}
if os.path.exists(p):
    with open(p) as f:
        d = json.load(f)
ws = os.path.realpath(os.path.expanduser(sys.argv[1]))
d.setdefault("projects", {}).setdefault(ws, {})["hasTrustDialogAccepted"] = True
d["hasCompletedOnboarding"] = True
mode = os.stat(p).st_mode & 0o777 if os.path.exists(p) else 0o600
fd, tmp = tempfile.mkstemp(dir=os.path.dirname(p), prefix=".claude.json.")
with os.fdopen(fd, "w") as f:
    json.dump(d, f, indent=2)
os.chmod(tmp, mode)
os.replace(tmp, p)
`

// claudeTrustCommand marks exactly dir trusted for Claude Code.
func claudeTrustCommand(dir string) string {
	return "python3 -c " + router.ShellQuote(claudeTrustScript) + " " + router.ShellQuote(dir)
}

func codexTrustArgs(dir string) []string {
	return []string{"-c", "projects={" + tomlString(dir) + `={trust_level="trusted"}}`}
}

// tomlStringArray renders ss as a TOML array of basic strings — the form
// Codex's -c parses as TOML.
func tomlStringArray(ss []string) string {
	quoted := make([]string, len(ss))
	for i, s := range ss {
		quoted[i] = tomlString(s)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

// tomlString renders s as a TOML basic string: `\` and `"` escaped,
// control characters as \uXXXX.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// claudeLoginURLs are Claude Code's OAuth authorize URLs (LOOM-317): a
// PKCE authorization-code request, so each carries these parameters.
var claudeLoginURLs = func() []router.LoginURL {
	params := []string{"client_id", "response_type", "code_challenge", "state"}
	return []router.LoginURL{
		{Host: "claude.com", Path: "/cai/oauth/authorize", Params: params},
		{Host: "platform.claude.com", Path: "/oauth/authorize", Params: params},
		{Host: "claude.ai", Path: "/oauth/authorize", Params: params},
		{Host: "console.anthropic.com", Path: "/oauth/authorize", Params: params},
	}
}()

// codexProfileCheck is a shell test that Codex profile name
// (registry.ValidatePersona has accepted it: no '/', quote or "..") is
// defined on the target, where `codex --profile` reads it.
func codexProfileCheck(name string) string {
	return `test -f "${CODEX_HOME:-$HOME/.codex}/"'` + name + `.config.toml'`
}
