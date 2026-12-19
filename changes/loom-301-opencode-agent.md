### Added

- An opt-in `opencode` agent type (LOOM-301), registered with `LOOMUX_AGENT_TYPES=opencode` and
  chosen only when a user asks for opencode: dispatches can run on whatever model the target
  user's opencode config picks (an OpenCode Go model, say). opencode runs in its interactive TUI,
  so a person can attach as with the other agents. Its completion signal comes from a small
  plugin Loomux writes into the private marker directory for each launch and names in that
  process's `OPENCODE_CONFIG_CONTENT`; nothing in the user's own opencode config is written.
  Permission requests and questions in its TUI become needs-attention. It needs opencode 2.5.1 or
  later, takes no model pin (its TUI has no `--model`), and doesn't launch on a target whose
  `permission_mode` is `accept-edits` or `manual`. Unset, nothing changes for `claude-code` and
  `codex`.
