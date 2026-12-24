# agents

The agent-type adapters: what Loomux knows about launching each supported
agent CLI (design spec §6). `app.DefaultAgentTypes` registers them; the
router only sees the resulting `router.AgentType` values.

Rule for every adapter: whatever the agent needs from Loomux is passed
**per launch** (CLI flags, plus the `LOOMUX_*` env vars `router.launchAgent`
sets). Never edit the target's own agent config (`~/.claude/settings.json`,
`~/.claude.json`, `~/.codex/config.toml`). Targets can be shared work hosts
(workhost is one), and that config belongs to the person who uses them. The
one exception is two keys in `~/.claude.json` that Claude Code has no flag
for: see "Claude Code workspace trust" below.

## Completion hooks (LOOM-75)

Every agent is `completion.TierMarker`: a turn is finished when
`$LOOMUX_MARKER_PATH` exists on the target. The adapter injects the hook
that creates it:

| agent-type | injected args | fires on | side effects |
|---|---|---|---|
| `claude-code` | `--settings '{"hooks":{"Stop":[…]}}'` | `Stop` (each finished turn) | Layered over the user's settings for this process only. The user's own hooks still run. |
| `codex` | `-c 'notify=["sh","-c","…","loomux-notify"]'` | notify event `agent-turn-complete` | Replaces the user's own `notify` program for this process only. |
| `opencode` (opt-in) | none: a launch setup writes a plugin and sets `OPENCODE_CONFIG_CONTENT` | the top-level session's `session.execution.*` end | Plugin file in the marker directory; merged over the user's config for this process only. See [opencode](#opencode-loom-301-opt-in). |

The marker directory is created by the router before launch: a per-user
`0700` directory on the target, or the configured `LOOMUX_MARKER_DIR`
(see `completion/README.md`). The hook command (`touchMarker` in
`agents.go`) re-creates it with umask 077 if it has gone missing, then
`touch`es the marker. It does nothing when `LOOMUX_MARKER_PATH` is unset.

`agents_test.go` checks the generated settings and notify values, and
also runs the hook commands under `sh` to confirm they create the marker
(and ignore events that aren't a finished turn).

### Version floor

Each adapter sets a `VersionCheck` with a `Min` version. A CLI below it
fails the dispatch before any task is created, with the error
`agent version too old for completion hooks (…)`. The floors are the
oldest releases on which a real turn was verified to write its marker
(2026-10-02): claude **2.1.0** (verified 2.1.287), codex **0.150.0**
(verified 0.150.1). workhost had claude 2.1.287 and codex 0.159.3/0.154.0 on
that date. Only lower a floor after verifying an older release.

The check runs `claude --version` / `codex --version` on the target's
non-interactive `PATH`. LOOM-79 (absolute agent paths) changes how the
binary is found; the check should follow it.

## Launch profiles (LOOM-78)

A fresh interactive agent used to stop at its trust dialog or at a
per-tool approval prompt. Its first message was typed in with send-keys
before the TUI was ready: Claude Code's trust dialog has **"No, exit"**
pre-selected, so a typed message plus Enter could quit the agent. Each
adapter now carries a `router.LaunchProfile`. Every part of it is passed
on the command line, for that launch only, except Claude Code's workspace
pre-trust, which writes two keys to `~/.claude.json`:

```
<binary> <permission args> <trust args> <completion hook args> -- '<first message>'
```

### Defaults

| | `claude-code` | `codex` |
|---|---|---|
| Permission args (mode `auto`) | `--permission-mode auto` | `--ask-for-approval on-request --sandbox workspace-write` |
| Runs without asking | Whatever Claude Code's auto-mode classifier judges routine: edits and ordinary commands. | Commands inside Codex's sandbox: read anywhere, write inside the workspace and temp dirs, **no network**. |
| Still asks a human | Anything the classifier flags as risky. | Anything the model wants to run outside the sandbox (network, writes elsewhere). |
| Workspace pre-trust | Before each launch, `hasTrustDialogAccepted` for exactly that workspace path in `~/.claude.json`, and `hasCompletedOnboarding` for the user (see below). | `-c 'projects={"<workspace>"={trust_level="trusted"}}'` for this process. Nothing is written to `~/.codex/config.toml`. |
| First message | Positional argument after `--`. | Positional argument after `--`. |

**Codex's startup update check.** Codex's TUI checks for a newer release
at startup and, when one exists, draws a blocking "Update available" menu
that offers to run `curl … | sh` on the target (LOOM-260). Every Codex
launch therefore passes `-c check_for_update_on_startup=false`, the
top-level key Codex 0.162.0 documents as "checks for Codex updates on
startup and surfaces update prompts. Set to `false` only if your Codex
updates are centrally managed" (`codex-rs/config/src/config_toml.rs`).
`-c` parses its value as TOML (`codex-rs/utils/cli/src/config_override.rs`),
so this is a boolean, not the string `"false"`. Like the other launch
flags it applies to that process only: `~/.codex/config.toml` is never
edited, and the pinned CLI in the agent image (or whatever provisioning
put on the target) is the only source of updates.

Agents run in each CLI's own **automatic** mode, never the "skip
everything" modes (`--dangerously-skip-permissions`, `bypassPermissions`,
`--dangerously-bypass-approvals-and-sandbox`); user decision 2026-10-04. A
target can tighten this with `permission_mode` (`auto`, `accept-edits` or
`manual`; empty means the agent-type's default, `auto`). Each agent-type
maps the modes to its own flags (`LaunchProfile.PermissionModes`), so
per-target policy (LOOM-89) can restrict, say, a work-only host. Anything
a mode still asks about stops at a prompt in the pane. LOOM-97 surfaces
those in chat: `DetectPrompt` (prompts.go) reads the prompt off the pane,
the task becomes `needs-attention`, and the next chat message answers it
(see the design spec's failure modes). `testdata/` holds the Claude Code
screens it is tested against, captured from a real target. The Codex ones
are reconstructed, not captured, so re-check them against a real Codex.

**Claude Code workspace trust.** Claude Code has no per-launch flag to
trust a folder; trust lives in the user's `~/.claude.json`. Before every
launch Loomux runs a small Python 3 script on the target
(`claudeTrustCommand`) that sets `projects["<realpath of the workspace>"]
.hasTrustDialogAccepted = true`. It keeps every other key, writes
atomically and keeps the file's mode. This script is the one place Loomux
writes to an agent's own config. The trust (approved 2026-10-04) is
scoped to that exact path, never a global trust, and covers both directories
Loomux creates and existing ones a workspace is attached to. It needs
`python3` on the target. If it fails, the launch goes ahead and the trust
dialog shows in the pane.

The same script sets one more key, `hasCompletedOnboarding = true`
(approved 2026-12-24), on every target. It is not scoped to a path: it
skips Claude Code's first-run screen (the theme choice) for that user on
that target, also when they open Claude Code themselves. `claude auth
login`, which is Loomux's sign-in, doesn't set it, so on a machine where
nobody has opened Claude Code yet the launch would stop there, and
Loomux would report a signed-in agent as not signed in. It doesn't hide
a missing sign-in: Claude Code then answers "Please run /login", which
Loomux reports. `pre_trust: false` turns off both keys.

**First message on the command line.** Passing the first message as an
argument removes the send-keys race on turn 1. Turns 2 and later are
still typed in, after the previous turn's completion marker. That marker
shows the agent is waiting for input. **Trade-off: on a shared host
the first message is visible to other users.** While the agent runs, the
message is in its argv, which any user on the target can read with `ps`
or `/proc/<pid>/cmdline`. Where that matters, set `prompt_as_arg` to
`false` for that agent type in `LOOMUX_AGENT_PROFILES` (e.g.
`{"claude-code":{"prompt_as_arg":false}}`), and the first message is
typed into the pane like the rest.

### Overrides

`LOOMUX_AGENT_PROFILES` (read by `app.LoadConfig`, applied by
`router.AgentTypeRegistry.ApplyProfileOverrides`) is a JSON object keyed
by agent type. Every field is optional; an absent field keeps the
default.

```json
{
  "claude-code": {"permission_args": ["--permission-mode", "plan"]},
  "codex": {"permission_args": ["--ask-for-approval", "untrusted", "--sandbox", "read-only"],
            "pre_trust": false,
            "prompt_as_arg": false}
}
```

- `permission_args`: replaces the default list. `[]` means no flags (the
  CLI's own interactive default).
- `pre_trust: false`: drops the trust args; for Claude Code, Loomux then
  writes neither key to `~/.claude.json`. `true` can't add a trust
  mechanism to an agent that has none.
- `prompt_as_arg`: on or off.

Unknown keys and unknown agent types fail startup, so a typo can't leave
the default posture in force. The effective profiles are logged at
startup (`agent launch profile`). Per-target overrides (a stricter
posture on a shared host than on a dedicated one) are LOOM-89.

## opencode (LOOM-301, opt-in)

`OpenCode()` is the `opencode` agent type: opencode's interactive TUI in
the pane, so a person can attach and steer it like the others. It is
**opt-in**: `app.OptionalAgentTypes` holds it, and it is registered only
when `LOOMUX_AGENT_TYPES=opencode` is set. Without that nothing changes:
targets aren't probed for it and the routing model isn't offered it. Its
description tells the routing model to pick it only when the user asks for
opencode by name.

Launch, for each task:

```
sh -c '<launch setup>' loomux-launch /abs/opencode --standalone --prompt='<first message>'
```

- **Completion: a plugin, not a flag.** opencode has no `Stop` hook and
  takes no hook on its command line; its 2.x server loads plugins from
  directories its config names. So the launch runs a small setup script
  (`router.AgentType.LaunchSetup`) in the pane first. It writes
  `opencode_plugin.js` to `<marker dir>/opencode-plugin/server.js` (via
  a temp name and a rename, and left alone when unchanged, because
  opencode watches its plugin files and would reload it in every running
  opencode). opencode runs the code it loads from there, so the setup
  first checks that the marker directory and the plugin directory are
  both the target user's own, not symlinks, and writable by no one else,
  and refuses to start opencode otherwise. The default marker directory
  is (0700); a configured `LOOMUX_MARKER_DIR` is used as it is, so it
  must be too. It then exports
  `OPENCODE_CONFIG_CONTENT={"plugin":["<that dir>"]}` and
  `OPENCODE_DISABLE_AUTOUPDATE=1` and execs opencode. opencode merges that
  config over the user's own, so their own plugins and providers still
  load, and nothing of theirs is written. A setup that can't write the
  plugin, or a marker path that can't go into JSON as it is, exits with an
  error instead of running opencode without its completion signal.
- **The plugin** subscribes to opencode's event stream. When a top-level
  session's execution ends (`session.execution.succeeded`, `.failed` or
  `.interrupted`), it saves `{"last_assistant_message": …, "outcome": …}`
  beside the marker (`LastMessageKey` is `last_assistant_message`) and
  then creates the marker, the same contract as the other hooks. The
  turn belongs to the top-level session that last got a user message
  (`session.inbox.enqueued` with a `user` item: Loomux's `--prompt` and
  typed turns, or a person's): only its end counts, so a person who opens
  another session in the same TUI neither ends Loomux's turn nor holds
  it, and their message to that session moves the turn there (Loomux's
  next message goes to whichever session the TUI shows). A subagent
  session's own end never counts: a session is a subagent if its
  `session.created` event names a parent or, for one first seen without
  that event, if opencode's `session.get` does (a failed lookup is asked
  again). The session ending while subagents it started still run isn't
  the end either: their results wake it again, and its next end is. No
  delay stands in for that wake (a slow one would end the turn while the
  agent still works): a session never woken, like a subagent that never
  finishes, is left to Loomux's own turn bounds (`NoProgressTimeout`,
  `MaxTurnDuration`). Before waiting, subagents `session.get` reports
  idle are dropped (an end this plugin missed). An interrupt (a rejected
  permission, Escape) always ends the turn.
- **`--standalone`** runs opencode's server inside the launched process.
  Without it the TUI attaches to the user's shared background service,
  which neither loads this launch's plugin nor sees `LOOMUX_MARKER_PATH`.
- **First message:** opencode's positional argument is the directory to
  start in, so the first message goes in `--prompt=<message>`
  (`LaunchProfile.PromptFlag`), one word, so a message starting with `-`
  stays the flag's value. Later turns are typed into the pane.
- **Blocked:** `DetectOpenCodePrompt` reads opencode's own prompts off the
  pane: a permission request (`△ Permission required`, choices in a row:
  `Allow once  Always allow  Reject`, keys `⇆ select  enter confirm`) and
  its question tool (`Questions`, numbered options, the last
  `Type your own answer`, keys `↑↓ select  enter submit`). Both become
  needs-attention. Only the box the key line ends counts (the unbroken
  run of `┃` lines above it), so a reply quoting a prompt's words isn't
  one. `OptionKeys` moves the permission row with Left/Right;
  `PromptLabels` (opencode's own: Claude Code's and Codex's answers are
  unchanged) make "approve" pick `Allow once`, "deny" pick `Reject` (which
  interrupts opencode's turn, so the plugin ends it), and words go into
  `Type your own answer`. The screens it is tested
  against, `testdata/opencode-*.txt`, were captured from opencode 2.5.1.
  A plain capture keeps no colour, so the selected option is taken to be
  the first, as on a fresh prompt.
- **Wedged:** if no marker ever comes (the plugin didn't load), the usual
  bounds end the turn: no pane change for `NoProgressTimeout`, or
  `MaxTurnDuration`. The pane is left to attach to.
- **Interrupt:** opencode stops a running turn on a *second* Escape (the
  first shows "esc again to interrupt"), and two sent back to back read as
  one sequence, so `InterruptKeys` is `Escape, Escape` and the router
  pauses 300 ms between keys.
- **Permissions:** no flags by default: opencode's own permission rules,
  from the target user's opencode config, decide, and an `ask` rule stops
  at a prompt Loomux surfaces. Never `--auto` by default: it approves
  everything not explicitly denied, with no sandbox or classifier, the
  "skip everything" posture ruled out on 2026-10-04. An operator can opt in
  with `LOOMUX_AGENT_PROFILES={"opencode":{"permission_args":["--auto"]}}`.
  opencode has no flag for a stricter posture, so on a target whose
  `permission_mode` is `accept-edits` or `manual` it doesn't launch
  (`LaunchProfile.StrictModes`, error `permission mode not supported`),
  refused before anything runs on the target.
- **No model pin:** the TUI has no `--model` or effort flag (only
  `opencode run -m` does), so a target's `agent_args` pin for opencode
  fails the launch rather than run unpinned. The model is whatever the
  target user's opencode config picks.
- **Sign-in:** the probe runs `opencode auth list` (a row per credential,
  `… stored` or `… environment`; nothing at all when signed out). Sign-in
  opens `opencode auth login` for a person to finish.
- **Version floor 2.5.1**, the release this was verified on (2026-12-18):
  the plugin needs opencode 2.x's plugin API (`setup(ctx)`,
  `ctx.event.subscribe`) and its `session.execution.*` events.

`TestOpenCode_LiveTUI` drives a real opencode in tmux through the real
launch setup: a first turn from `--prompt`, a typed second turn, a
permission prompt read off the pane and rejected, a long turn
interrupted with `InterruptKeys`, and a turn that runs a subagent (one
marker, after the parent's reply), each ended by the plugin's marker. It
spends a few model calls, so it runs only with `LOOMUX_TEST_OPENCODE=1`
(`LOOMUX_TEST_OPENCODE_MODEL=provider/model` picks the model). The plugin's
own logic is tested under Node (`TestOpenCode_PluginSignalsTurnEnds`,
skipped without `node`).
