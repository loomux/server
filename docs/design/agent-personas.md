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
| launch | Codex only: `$CODEX_HOME/<name>.config.toml` (default `~/.codex`) is a file on the target, checked with the agent's env file loaded (a vault credential may set `CODEX_HOME`) | same; a check that can't reach the target fails the launch with the unreachable target's class instead |
| pane | Codex only: the same check, again, in the pane just before the agent starts, after its environment is sourced (the pane inherits the tmux server's environment, which a fresh shell doesn't) | the pane exits 1 before the agent starts; the launch fails |
| API retry | an `Idempotency-Key` retry of a request already accepted gets its job back (or `422` for a different body); the allow-list is checked only for a request not seen before | none: what was accepted stands |
| resume | the conversation's open task, when its agent is still live (at a prompt too), was launched as the same persona | same; the open task is left as it was |
| relaunch | a follow-up naming no persona, whose conversation's agent must be launched again (its session died or its task ended), runs as the persona the conversation's last agent task ran as; that persona goes through every launch check above again | same; nothing launched |
| provision | a `provision_workspace` turn checks the persona against the new workspace's target before any clone offer, install offer or workspace is made | same; nothing provisioned |
| offer | a "yes" runs the offer's turn with the offer's persona (the conversation's, when the turn that made it named none); a yes naming another persona runs nothing; the offer's persona is checked against its target's allow-list again when the yes comes, before any install, clone or workspace | same; the offer is recorded denied |

The allow-list is read twice at launch (before the probe and on the row
the launch reads its pin from), so a list changed meanwhile still holds.

Two requests with the same `Idempotency-Key` sent at once, while the
allow-list changes, leave one window: if the first passes the allow-list
check and the second, checked after the change, is refused before the
first is stored, the second gets the `400` although the first is then
accepted. A later retry of that key gets the stored job. Nothing runs
that the allow-list refused when it was checked, so this is left as a
documented window rather than a per-key lock (review of #607).

Codex needs the extra check because it starts on its defaults when the
profile file is missing (Codex 0.163.0, checked 2026-12-18: no error,
the session header showed the account's default model). Claude Code
refuses an unknown `--agent` itself (2.1.351, interactive and `-p`: "agent
not found", exit 1), and agents can come from places a file test can't
see (plugins, the project), so no check is added for it.

A turn that names no persona carries on with the open task as it is, a
persona included: continuing a conversation doesn't need the field
repeated. That holds across a relaunch too (review of #607): when the
open agent's session has died, or its task has ended, the fresh agent
runs as the persona the conversation's newest agent task ran as. Without
that, a follow-up would quietly bring the agent back as the default
persona, which is what fail-closed rules out. The carried-over persona
is only ever one an earlier dispatch's API field asked for, and it is
checked against the target's allow-list again at the relaunch: one since
taken off the list, or not allowed for the agent type the router now
picks, fails the turn (`persona_refused`, saying the persona is the
conversation's); start a new conversation to run without it. A follow-up
that names a persona while no live agent runs launches as that one: a
dead agent has no persona left to keep. A turn naming a persona for a conversation whose agent runs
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
- **The allow-list** is set only through the target API (`POST
  /api/v1/targets`, `PUT /api/v1/targets/{id}`), like `agent_args`. There
  is no separate admin role: every `/targets` route takes the same client
  auth as the rest of the API (`requireAuth`), so any authenticated
  client can change it. Gating these routes behind a narrower role is the
  owner's call and isn't part of this change.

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
