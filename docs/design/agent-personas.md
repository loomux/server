# Personas per dispatch (LOOM-350)

Status: design note for PR "LOOM-350", 2026-12-18. Closes loomux/server#600.

## Why

A persona is a named agent profile: a model, an effort, the tools an
agent may use and the instructions it works under. Claude Code calls it
an agent (`claude --agent <name>`, from `~/.claude/agents`, a project's
`.claude/agents` or a plugin), Codex a profile (`codex --profile <name>`,
`$CODEX_HOME/<name>.config.toml` since Codex 0.163). An orchestrator that
dispatches a reviewer wants the reviewer persona, not whatever the
account's default agent is, and must be sure it got it.

## Shape

- **Request.** `POST /api/v1/dispatch` takes `persona` (optional). It is
  kept on the dispatch row (`dispatches.persona`), so a queued job runs
  from its row alone, and is part of the idempotency fingerprint (only
  when set, so an older request's key still matches after the upgrade).
- **Allow-list.** Each target says, per agent type, which personas a
  dispatch may launch it as: `personas: {"claude-code": ["reviewer"],
  "codex": ["review"]}` on the target API, stored in `targets.personas`
  as JSON. Per target, like `agent_args` and `permission_mode`: a persona
  is a file on that host, and a host's owner decides what runs there.
- **Launch.** The adapter maps the name to its CLI's flag (Claude Code
  `--agent`, Codex `--profile`), one shell-quoted argument after it. The
  task records the persona (`tasks.persona`), shown in attach-info.

## Fail closed

A dispatch that names a persona never runs without it:

| where | what is checked | refusal |
|-------|-----------------|---------|
| API | the name's form (1-64 of `[A-Za-z0-9._-]`, starting alphanumeric, no `..`) | `400` |
| API | some target allow-lists it for an agent type this server launches as a persona; a server with no check configured takes none | `400` (`500` if the check itself fails) |
| launch | the turn's own target allow-lists it for the agent type the router chose, and that agent type takes a persona | job fails, class `persona_refused`; nothing launched |
| launch | Codex only: `$CODEX_HOME/<name>.config.toml` (default `~/.codex`) is a file on the target, checked with the agent's env file loaded (a vault credential may set `CODEX_HOME`) | same |
| pane | Codex only: the same check, again, in the pane just before the agent starts, after its environment is sourced (the pane inherits the tmux server's environment, which a fresh shell doesn't) | the pane exits 1 before the agent starts; the launch fails |
| API retry | an `Idempotency-Key` retry of a request already accepted gets its job back (or `422` for a different body); the allow-list is checked only for a request not seen before | none: what was accepted stands |
| resume | the conversation's open task was launched as the same persona | same; the open task is left as it was |
| offer | a "yes" runs the offer's turn with the offer's persona; a yes naming another persona runs nothing | same; the offer is recorded denied |

The allow-list is read twice at launch (before the probe and on the row
the launch reads its pin from), so a list changed meanwhile still holds.

Codex needs the extra check because it starts on its defaults when the
profile file is missing (Codex 0.163.0, checked 2026-12-18: no error,
the session header showed the account's default model). Claude Code
refuses an unknown `--agent` itself (2.1.351, interactive and `-p`: "agent
not found", exit 1), and agents can come from places a file test can't
see (plugins, the project), so no check is added for it.

A turn that names no persona carries on with the open task as it is, a
persona included: continuing a conversation doesn't need the field
repeated. A turn naming a persona for a conversation whose agent runs
without one is refused: a running agent can't change persona, and
answering as the wrong one would ignore the request.

## Precedence against `agent_args` pins (owner decision)

**Pins win.** The persona's flag goes before the target's pinned model and
effort flags, and both CLIs let an explicit flag override the profile:

- Claude Code 2.1.351: `--agent` with an agent whose `model` is haiku ran
  haiku; adding `--model sonnet` ran sonnet (checked 2026-12-18, `-p
  --output-format json`, `modelUsage`).
- Codex 0.163.0: a profile with `model = "probe-model-a"` and effort low
  showed both in the session header; adding `-m probe-model-b -c
  model_reasoning_effort="high"` showed those instead.

So a persona can't loosen a host's pin (no Fable, no max effort on a work
host), which is what the pin exists for. The alternatives considered:
the persona wins (a persona would bypass the host owner's pin), or
refusing a persona on a pinned target (stricter, but makes personas
unusable on exactly the hosts that pin). Tested by
`TestDispatch_PersonaWithPin` (router) for the argument order.

## Who can set it

- **The dispatch API's `persona` field** is the only input. It reaches the
  router as `router.WithPersona`, an unexported field of
  `DispatchOptions`: the routing model, which is given those options,
  can't read it, and `Decision` has no field to set one.
- **The message can't.** It is passed after `--`, one argument; text such
  as `-- --agent reviewer` or `persona: reviewer` stays in it
  (`TestDispatch_PersonaNeverFromMessage`, like LOOM-307's
  `-- --model fable`).
- **The allow-list** is set only through the target API, behind the same
  admin auth as `agent_args`.

## Storage

Migration `00040_personas.sql`: `targets.personas TEXT '{}'`,
`tasks.persona TEXT ''`, `dispatches.persona TEXT ''`. Existing rows allow,
ask for and ran with none.

## Not in scope

- Choosing the agent type by persona: the router picks the agent type as
  before; a persona allowed only for the other type fails the turn
  (`persona_refused`) rather than switching types.
- Checking a Claude Code agent's definition on the host, or a Codex
  profile kept as `[profiles.<name>]` in `config.toml` (the older form):
  the latter is refused by the file check, which fails closed.
- Clients' forms (web, TUI) for the field and the allow-list.
