# loomux-server — Loomux core (chat-driven multi-agent orchestration)

This repo is the implementation of **Loomux**: a chat-driven interface to on-demand,
tmux-backed coding agents, with a lightweight swappable router model deciding
routing/relay between the chat and the agent fleet. A human can SSH in and
attach to a running agent's tmux session directly, without breaking the
automated side.

## Local overlay

`CLAUDE.local.md` is the maintainer's local overlay. It is git-ignored and
never committed. It names the maintainer's trackers, the handoff tool and its
mailbox, local paths and machine-specific notes, which don't belong in a
public repo. **If it exists, read it before you start work: its rules apply
as if they were written here.** Look for it next to this file and, in a
linked git worktree, in the main working tree (the first path that
`git worktree list` prints), where it usually is. The import below loads
only the copy next to this file, so in a worktree read the main tree's copy
yourself. Commit nothing from it, and quote none of it in code, docs,
commit messages, PR or issue text.

@CLAUDE.local.md

## Design

The design spec lives at `docs/design/core-design.md` in this repo. **It is
the working reference**: if building something reveals the design needs to
change, update this copy and say so in your handoff (see "Maintainer's
trackers and handoffs" below). Don't silently diverge from the design
without flagging it back.

Covers: workspace registry + pluggable storage, execution targets
(local/remote via SSH), pane kinds + tmux interaction/takeover, tiered
completion detection, the hybrid credential model, router-model integration,
client auth, and versioning. Explicitly **out of scope for this repo**: the
web/Android/iOS clients (their own future repos/specs) and a specific
router-model vendor choice.

## Status

**Pre-alpha** (`README.md` › Status): the packages exist and ship as 0.x
releases (`CHANGELOG.md`, `docs/release/versioning.md`), and `/api/v1` may
still change before 1.0. Each top-level package's `README.md` (`registry/`,
`targets/`, `orchestrator/`, `completion/`, `credentials/`, `router/`,
`api/`, …) says what belongs in it and which spec section it implements.

## Maintainer's trackers and handoffs (critical)

- The maintainer tracks this work in private trackers and notes that live
  outside this repository. **Never write to them in any way** (create,
  update, close, delete, comment, relabel, change settings), and don't
  improvise REST or token access to them, even if credentials are visible
  in context. Only the maintainer's own tooling writes there.
- When you finish (or get blocked on) ticket-relevant work, report it
  through the handoff process the local overlay describes, not by writing
  files into another repository. The body: what you did, commits and PRs,
  verification evidence, blockers, and what remains.
- Do any start-of-session steps the overlay lists before starting new work.
- **No overlay in either place?** Then you don't have the handoff process:
  don't guess one. Stop and ask the person who started you how to report.

## Guardrails

- Follow the design spec (`docs/design/core-design.md`) — it's the result of
  a full brainstorming pass with real tradeoffs already argued through (see
  its own text for the reasoning behind each decision, e.g. why agents run
  in native interactive mode rather than headless). Don't reopen settled
  decisions without a concrete reason surfaced during implementation.
- Standard engineering workflow applies once code starts (TDD, etc.) — no
  Loomux-specific process rules beyond what's already in the design spec.

## Running the tests

- Keep `TMPDIR` short: SSH sockets live under `$TMPDIR/loomux/`, and a long
  one fails `TestManaged_ControlPathBoundedForLongHosts` (`targets`).
- An opt-in live test is skipped unless the variables it needs are set
  (look for `os.Getenv` in the test and in the helpers it calls, such as
  `ConfigFromEnv`). Run just that test with `-v -count=1`, so the output
  shows it ran: a plain run hides a skip.
- The local overlay may require a bounded way to run `go` on a shared
  machine. Use it when it does.
