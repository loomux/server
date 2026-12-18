package agents

import (
	_ "embed"
	"regexp"
	"strings"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
)

// openCodeMinVersion is the oldest opencode release the adapter was
// verified on (2026-12-18, opencode 2.5.1, a real turn per case: the
// plugin's marker on a finished turn, on a subagent turn, and on a
// rejected permission; the permission and question screens). The plugin
// uses opencode 2.x's plugin API (a default export with setup(ctx)) and
// its session.execution.* events; 1.x loads neither.
const openCodeMinVersion = "2.5.1"

// openCodePlugin is the completion plugin (opencode_plugin.js) the
// launch setup writes on the target.
//
//go:embed opencode_plugin.js
var openCodePlugin string

// openCodePluginDir is where, beside the task's marker, the launch setup
// writes the plugin: in the marker directory. opencode runs the code it
// loads from there, so the setup refuses to start it unless both
// directories are the target user's own, not symlinks, and writable by
// no one else. The default marker directory is (0700, checked by
// completion.ResolveMarkerDir); a configured LOOMUX_MARKER_DIR is used
// as it is, so it must be too.
const openCodePluginDir = "opencode-plugin"

// OpenCode is the "opencode" agent-type (LOOM-301): opencode's
// interactive TUI, completion via a plugin that Loomux writes for each
// launch. It is opt-in: app registers it only when LOOMUX_AGENT_TYPES
// names it.
//
// opencode has no Stop hook and takes no hook on its command line; it
// loads plugins from directories its config names. So the launch runs
// LaunchSetup first, in the pane: it writes opencode_plugin.js into the
// marker directory and points this one process at it with
// OPENCODE_CONFIG_CONTENT, which opencode merges over the user's own
// config (their own plugins still load; nothing of theirs is written).
// The plugin creates $LOOMUX_MARKER_PATH when a turn finishes.
//
// --standalone runs opencode's server inside this process. Without it
// the TUI attaches to the user's shared background service, which
// neither loads this launch's plugin nor sees its LOOMUX_* variables.
func OpenCode() router.AgentType {
	return router.AgentType{
		AgentConfig:    completion.AgentConfig{Tier: completion.TierMarker, DetectPrompt: DetectOpenCodePrompt},
		LaunchTemplate: "opencode",
		Binary:         "opencode",
		// `opencode auth list` prints one row per credential, "<provider>
		// <name> stored" or "… environment" (a key in its env), and
		// nothing at all when there is none (opencode 2.5.1).
		AuthCheck: &router.AuthCheck{
			Args:      []string{"auth", "list"},
			LoggedIn:  regexp.MustCompile(`(?m)^\S.*\s(?:stored|environment)\s*$`),
			LoggedOut: regexp.MustCompile(`\A\s*\z`),
		},
		// `opencode auth login` asks which provider, then how to sign in
		// to it, in the terminal: a person attaches to finish it.
		SignIn: &router.SignIn{
			Args: []string{"auth", "login"},
		},
		LastMessageKey: "last_assistant_message",
		// opencode's TUI interrupts on a second Escape: the first only
		// shows "esc again to interrupt" (2.5.1).
		InterruptKeys: []string{"Escape", "Escape"},
		Description: `The opencode CLI ("opencode"), on whichever model its own config picks (e.g. an OpenCode Go ` +
			`model). Only when the user explicitly asks for opencode; never as a default.`,
		LaunchSetup: openCodeLaunchSetup(),
		StartupArgs: []string{"--standalone"},
		// No LaunchArgs: opencode's TUI has no --model or effort flag
		// (2.5.1; only `opencode run` takes -m), so a target that pins a
		// model for opencode fails the launch instead of running unpinned.
		Profile: router.LaunchProfile{
			// No flags: opencode's own permission rules, from the target
			// user's opencode config, decide; an "ask" rule stops at a
			// prompt, which Loomux surfaces as needs-attention. Never
			// --auto by default: it approves everything not explicitly
			// denied, with no sandbox or classifier, which is the "skip
			// everything" posture (user decision 2026-10-04). An operator
			// can opt in with LOOMUX_AGENT_PROFILES
			// {"opencode":{"permission_args":["--auto"]}}.
			PermissionArgs: []string{},
			// opencode has no flag for a stricter posture than its own
			// rules, so a target set to accept-edits or manual doesn't
			// launch opencode at all (StrictModes).
			PermissionModes: map[string][]string{registry.PermissionModeAuto: {}},
			StrictModes:     true,
			// opencode's positional argument is the directory to start in;
			// the first message goes in --prompt.
			PromptAsArg: true,
			PromptFlag:  "--prompt",
		},
		// opencode's permission choices are a row ("Allow once  Always
		// allow  Reject"), moved through with Left and Right; its
		// question options are a list, moved with Up and Down.
		OptionKeys: func(a *registry.Attention) (prev, next string) {
			if a != nil && a.Kind == registry.AttentionPermission {
				return "Left", "Right"
			}
			return "Up", "Down"
		},
		// opencode's options: "Allow once" / "Reject" on a permission,
		// "Type your own answer" on a question.
		PromptLabels: &router.PromptLabels{
			Approve:  []string{"yes", "allow once"},
			Deny:     []string{"no", "reject"},
			OwnWords: []string{"type your own"},
		},
		VersionCheck: &router.VersionCheck{
			Command:  "opencode --version",
			Parse:    router.ExtractDottedVersion,
			Min:      openCodeMinVersion,
			Requires: "the completion plugin (plugin API 2, session.execution events)",
		},
		Install: &router.AgentInstall{
			// opencode's own installer: a single binary in ~/.opencode/bin.
			Command: "curl -fsSL https://opencode.ai/install | bash",
			Login: "attach to the target and run `opencode auth login` to connect a provider (OpenCode Go, say); " +
				"opencode also signs in from a provider's API key in its environment",
		},
	}
}

// openCodeLaunchSetup is OpenCode's LaunchSetup script: write the plugin
// into the marker directory, point opencode at it, exec the CLI ("$@").
// The plugin goes to a temporary file first and is renamed into place,
// so two launches on one target never load a half-written one; an
// unchanged plugin isn't replaced, since opencode watches its plugin
// files and would reload it in every running opencode on the target. A path
// that can't be put in JSON as it is (a quote, a backslash, a control
// character) or a plugin that can't be written ends the launch with an
// error, rather than run opencode with no completion signal. Without
// LOOMUX_MARKER_PATH it just runs the CLI.
//
// OPENCODE_DISABLE_AUTOUPDATE keeps opencode from updating itself in the
// middle of a task; the CLI a target runs is the one provisioning put
// there (as with Codex, LOOM-260).
func openCodeLaunchSetup() string {
	const eof = "LOOMUX_OPENCODE_PLUGIN"
	if strings.Contains(openCodePlugin, eof) {
		panic("agents: opencode plugin contains its heredoc delimiter") // static data
	}
	plugin := openCodePlugin
	if !strings.HasSuffix(plugin, "\n") {
		plugin += "\n"
	}
	return `[ -n "$LOOMUX_MARKER_PATH" ] || exec "$@"
m=$(dirname "$LOOMUX_MARKER_PATH")
d=$m/` + openCodePluginDir + `
case $d in
*'"'* | *'\'* | *[![:print:]]*)
	echo "loomux: the marker directory's path can't be passed to opencode: $d" >&2
	exit 1 ;;
esac
umask 077
mkdir -p "$m" "$d" 2>/dev/null
# opencode runs what it loads from $d: only this user may write there,
# or in the marker directory that holds it.
for x in "$m" "$d"; do
	if [ -L "$x" ] || [ ! -d "$x" ] || [ ! -O "$x" ] ||
		[ -n "$(find "$x" -prune \( -perm -0020 -o -perm -0002 \) -print)" ]; then
		echo "loomux: $x must be a directory of this user's that no one else can write; not starting opencode" >&2
		exit 1
	fi
done
if ! { cat > "$d/server.js.$$" &&
	{ cmp -s "$d/server.js.$$" "$d/server.js" && rm -f "$d/server.js.$$" ||
		mv -f "$d/server.js.$$" "$d/server.js"; }; }; then
	echo "loomux: could not write opencode's completion plugin in $d" >&2
	rm -f "$d/server.js.$$"
	exit 1
fi <<'` + eof + `'
` + plugin + eof + `
OPENCODE_CONFIG_CONTENT="{\"plugin\":[\"$d\"]}"
OPENCODE_DISABLE_AUTOUPDATE=1
export OPENCODE_CONFIG_CONTENT OPENCODE_DISABLE_AUTOUPDATE
exec "$@"
`
}
