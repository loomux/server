### Added

- A dispatch can name a persona (LOOM-350): `persona` on
  `POST /api/v1/dispatch`, a Claude Code agent (`claude --agent`) or Codex
  profile (`codex --profile`) defined on the host. Each target allow-lists
  the personas each agent type may run as (`personas` on the target API).
  It fails closed: a persona no target allows is `400`, and one the turn's
  own target and agent type don't allow, a Codex profile that isn't
  defined there, or a conversation whose open agent runs as another
  persona fails the dispatch as `persona_refused` without launching
  anything. The router and the message can't set it; a target's
  `agent_args` pins still apply on top. attach-info and the dispatch show
  the persona. Migration 00040.
