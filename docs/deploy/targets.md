# Preparing a target: operator checklist

Do these once per execution target (a host Loomux runs agents on, e.g.
workhost or host-a) before dispatching agent work to it. Loomux sets
everything else **per launch**, on the command line, and doesn't edit the
target's own agent config (`~/.claude/settings.json`,
`~/.codex/config.toml`), except for two keys in `~/.claude.json` (see
"Claude Code's folder trust" below). Targets can be shared work hosts.

- [ ] **SSH access works** from the Loomux pod as the target user. See
  `ssh.md`.
- [ ] **Agent CLIs are installed and logged in** as the target user.
  Loomux probes for `claude`/`codex` before each launch and resolves an
  absolute path, so `~/.local/bin` doesn't have to be on the
  non-interactive `PATH`. If a CLI is missing, it offers an install,
  which runs only after you confirm. Logging in is always manual: run
  `claude` once and complete `/login`, and run `codex login`. Versions
  must be at least claude **2.1.0** and codex **0.150.0**; older ones
  are refused at launch (see `agents/README.md`).
- [ ] **`python3` is installed**, for Claude Code's folder trust and
  first-run screen. Claude Code stops at both, and has no per-launch flag
  to skip either. So before each claude-code launch Loomux sets two keys
  in the target user's `~/.claude.json` and leaves the rest as it is:
  - `hasTrustDialogAccepted`, for that one workspace folder: Claude Code
    doesn't ask "Do you trust the files in this folder?" there.
  - `hasCompletedOnboarding`, for the user: Claude Code doesn't open at
    its first-run screen (the theme choice). Signing in through Loomux
    leaves that screen unseen, and a task that stops at it is reported as
    not signed in.

  Codex needs neither: Loomux trusts the workspace per launch.

  To keep Loomux out of `~/.claude.json`, set `pre_trust` to `false` for
  `claude-code` in `LOOMUX_AGENT_PROFILES` (it applies to every target).
  Then, or without `python3`, do this once on the target:

  ```sh
  mkdir -p <workspace-root> && cd <workspace-root> && claude
  # pick a theme, choose "Yes, I trust this folder", then /exit
  ```

  `<workspace-root>` is the directory Loomux creates workspaces under on
  this target. A folder counts as trusted when one of its ancestors is,
  so every workspace below it is then trusted. To check, run `claude` in
  a fresh subdirectory: it should open with no trust prompt.
- [ ] **Shared host? Decide about prompts in argv.** By default the
  first message of a task is passed to the agent as a command-line
  argument (it avoids a send-keys race). While the agent runs, **any
  user on the host can read it** with `ps` or `/proc/<pid>/cmdline`. If
  that's not acceptable, set `prompt_as_arg` to `false` for the
  affected agent types in `LOOMUX_AGENT_PROFILES` (for example
  `{"claude-code":{"prompt_as_arg":false},"codex":{"prompt_as_arg":false}}`).
  The first message is then typed into the pane like every later one.
  The setting is global today; per-target policy is LOOM-89.
- [ ] **Nothing to do for completion markers** unless you set
  `LOOMUX_MARKER_DIR`. By default each target uses
  `$HOME/.cache/loomux/completion-markers`, which Loomux creates as
  `0700` and refuses if another user owns it. A configured
  `LOOMUX_MARKER_DIR` is used as-is on every target, so it must be
  writable only by the target user.

## Machines a plugin makes

A target with a `plugin` object was made by an installed plugin
(`plugins.md`). It is a managed remote target like any other, so this
checklist applies to its image rather than to a host you prepare: the
agent image carries tmux and the agent CLIs, the workspace root is
`/data/work`, and the folder trust and sign-in live on the machine's
data volume. What you can't do: change its host, user, port, key or
proxy, scan or pin its host key, or migrate it; the plugin owns those.

## Local targets

A target of kind `local` runs its agents on the loomuxd machine itself,
**as loomuxd's own user**. Treat it as fully trusted: whatever such an
agent runs can read loomuxd's database (and with it every vault
credential, since the master key is in loomuxd's environment), its SSH
keys, and loomuxd's own process environment. Loomux hands local
processes only an allow-listed environment (`PATH`, `HOME`, `TERM`, the
locale and a few more; never `LOOMUX_*`), but that only keeps secrets out
of casual reach: a process of the same user can still read them.

So local targets are off in the container image
(`LOOMUX_LOCAL_TARGETS=off`): registering one is refused with a `400`,
and an existing one fails to run with a plain message (`GET
/api/v1/targets` reports the setting as `local_targets`, so a client can
leave the choice out). Register the
machine you want agents on as a remote target instead. A bare `loomuxd`
binary leaves them on (`LOOMUX_LOCAL_TARGETS=on`), for a single-box
setup where the person running loomuxd is the person whose agents run.
