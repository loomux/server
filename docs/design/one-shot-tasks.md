# One-shot tasks: headless runs for reviewers (LOOM-351)

Status: implemented (LOOM-351). An opt-in exception to core-design §5
("agents run in their native interactive mode"); §3 and §5 point here.

## Why

A reviewer is asked one thing and answers once. Run in a pane it is an
interactive session that can be pasted into, that waits for completion
detection, and that stays open for a next turn nobody will send. The
headless forms both CLIs ship, `claude -p` and `codex exec`, fit this
exactly: one prompt in, one answer on stdout, process exit as the end.
§5 argued for interactive mode so a person can attach and steer, which a
one-shot gives up on purpose: nobody attaches to a reviewer.

## What a client does

`POST /api/v1/dispatch` with `one_shot: true`. The message is routed as any
other (the routing model picks the workspace and agent type). When the
turn reaches an agent, it runs headless instead of in a pane; the reply is
the run's stdout, as the CLI printed it (not rewritten by the relay
model), and the task (kind `one_shot`) keeps it as `output`.

`one_shot` is stored on the dispatch row (`dispatches.one_shot`), so a
queued job runs from its row after a restart, and it is part of the
idempotency hash only when set (requests from before keep their hash). An
offer made for a one-shot (install, clone, confirmation) runs a one-shot on
its "yes"; a one-shot "yes" to an offer made for a pane runs nothing.

## The run

1. The same preflight as a pane's launch (shared code,
   `router/launchprep.go`): the target's health, the CLI probed and its
   path resolved, credentials, sign-in, version check, the persona's
   allow-list and the target's `agent_args` pin.
2. The prompt: the earlier conversation in front (as for a fresh pane),
   then the message. A one-shot never resumes a task and never sends
   anything to the conversation's open agent.
3. The command: `LaunchTemplate`, the headless form's args, its own
   permission flags for the target's `permission_mode`, the persona's
   flags, the pin's flags, then whatever tells the CLI its prompt is on
   stdin (Codex's `-`; `claude -p` reads stdin with nothing), every
   argument shell-quoted. The prompt is never on the command line, which
   `ps` shows every user on the target: it is the run's stdin, a file.

   | | Claude Code | Codex |
   | --- | --- | --- |
   | headless form | `-p --output-format text` | `exec --skip-git-repo-check --color never` |
   | `auto` | `--permission-mode auto` | `--sandbox workspace-write` |
   | `accept-edits` | `--permission-mode acceptEdits` | `--sandbox workspace-write` |
   | `manual` | `--permission-mode manual` | `--sandbox read-only` |

   `codex exec` takes no approval policy (0.163.0: nobody is there to
   approve), so the mode maps to the sandbox alone. In `claude -p`, what a
   mode would ask about is refused. No completion hook is added: the
   process exiting is the signal.
4. The run is started **detached** on the target and polled, not held on
   one ssh connection: a review takes minutes, longer than a single
   RunOnce may last (2 minutes), and a dropped connection must not lose
   it. A private directory (`umask 077`) under the marker directory,
   `oneshot-<task id>`, holds `prompt` (written from a quoted heredoc, so
   it is only ever data), `out` (stdout), `err` (stderr), `pid`, `pidid`
   (the process's identity: its start time, from `/proc/<pid>/stat` or
   `ps -o lstart`, written before `pid`) and `rc`, the exit status,
   written last by rename. `out` and `err` are made 0600 before the agent
   starts, and the agent then runs with the target's own umask, not 077
   (review of #608). The script's variables are `LOOMUX_ONESHOT_`-prefixed,
   because the agent's env file is sourced in the same shell and a
   credential named like one of them would redirect the run. The command's stdin is
   `prompt`: a file, never a terminal or a pipe anyone writes to later,
   so the CLI reads its prompt, reaches end of file and can wait on no
   input. It runs under the target's `timeout -k 30 <limit+30s>` when it
   has `timeout(1)`, with its environment as a pane's: credentials from
   the env file it sources and deletes, `LOOMUX_TASK_ID`. The start
   returns once `pid` is written, so a stop always finds it.
5. loomuxd polls `rc` every 2 seconds (a failed poll is retried: the run
   goes on without us) until it appears, the limit passes (30 minutes,
   `router.WithOneShotTimeout`) or the dispatch is cancelled. Past the
   limit, or cancelled, it sends TERM to `pid` (timeout(1) passes it on,
   and KILLs the agent 30 seconds later itself), waits up to 45 seconds
   for the run to end, then sends KILL; and fails the task as `timeout`
   or `cancelled`. A stop signals nothing once `rc` is there, and nothing
   whose identity isn't `pidid` (checked again before the KILL): a pid
   whose run has ended can name another process by then, as after a
   restart, when reconciliation stops runs a previous loomuxd left
   (review of #608).
6. Then it reads `out` (at most 128 KiB, cut on a rune boundary with a
   note), and on a non-zero exit the last 4 KiB of `err`; both are
   redacted against the vault and the secret patterns **before** they are
   cut (64 KiB more is read for that), so a secret the cut would split
   leaves no fragment. Those extra 64 KiB are never kept, even when
   redaction shrinks the rest below the bound: a read that stopped at its
   limit may end inside a secret (stderr's may start inside one). What is
   kept is what redacting the kept part alone gives, up to where it
   differs from redacting the whole read, which is the start of any
   secret crossing the cut. The values the run was started with are
   redacted too, so a credential rotated or deleted while it ran still
   is, in the same pass as the vault's values, so two that overlap in the
   text go together. A private key's pattern has no length bound, so a
   `BEGIN`/`END ... PRIVATE KEY` marker left after redaction (a block cut
   by a read's bound, or never closed) has everything beyond it withheld,
   with a note; on stderr that happens before the last 4 KiB are cut, so
   the cut can't drop the marker and keep the key. The task ends
   `completed` (exit 0) or `failed`/`agent_exited` (the exit status and
   stderr's last line in the error), with `exit_code`, `output` and, on
   failure, `output_tail` (stderr). The directory is removed.

stdout and stderr are kept apart because both CLIs print progress, banners
and warnings on stderr (`codex exec` its header, `claude -p` a sign-in
warning, seen 2026-12-18 with Claude Code 2.1.351 and Codex 0.163.0).

## No pane

A `one_shot` task has no `tmux_session`. Everything that would reach a
session is guarded:

- attach-info and takeover (drive and watch): `409` `no_pane`, no hold.
- the router never finds it as the conversation's open task, never
  interrupts it, never asks the target whether its session lives.
- the reaper marks it reaped without a session to kill.
- startup reconciliation fails one a previous loomuxd left running
  (`session_lost`, "its output was not collected"), then stops its
  process (TERM, then KILL) and removes its directory, best effort; it
  never resumes its dispatch.
- a start call that fails (a cancel, a dropped connection) may have
  started the run anyway, or may still be starting it on the target: the
  run is marked `abandoned` (before its `pid` is read), stopped, and its
  files removed. The start script checks the mark after writing `pid`,
  so a start still running stops its own agent, and a run that finds the
  mark when its agent ends removes its own files, whichever side saw the
  mark first. The directory stays, holding only the mark.

## Not covered

- A shutdown cancels a running one-shot like any dispatch, and stopping
  it can take up to about 45 seconds (the TERM, the wait, then the KILL),
  longer than the 5 seconds `dispatch.Service.Shutdown` gives running
  jobs to unwind (`cancelGrace`). Shutdown then reports them still
  unwinding, and a process exit before the stop ends leaves the run to
  its own `timeout(1)` and to the next start's reconciliation.
- On a target where neither `/proc/<pid>/stat` nor `ps -o lstart` gives
  the identity, `pidid` is empty and loomuxd never signals the run: its
  own `timeout(1)` bounds it, or nothing does.

- After a loomuxd restart mid-run, its output is not collected. Its
  process is stopped at startup, but only if the target answers then;
  otherwise it runs to its own `timeout(1)` limit (none without it) and
  its directory stays.
- A target without `timeout(1)` relies on loomuxd's own limit, TERM and
  KILL; if loomuxd is gone, nothing bounds the run. Without it, KILL
  reaches the agent's process but not processes it started.
- The prompt file stays in the run's directory (0600, in a 0700 directory)
  while it runs; it is removed with the directory.
- The limit is the server's (30 minutes), not per request.
- Redaction reads 64 KiB past each cut: the longest a vault value can be
  (the credentials API refuses a longer one, `registry.MaxCredentialValue`),
  so a value that starts before the cut always ends inside the read. A
  vault value split by enough whitespace to stretch past that (the
  redactor matches values with whitespace inside them) across a cut could
  leave a fragment in what is kept. So could a private key block whose
  body alone is longer than the margin with neither of its markers in the
  read (a real key's is a few KiB).
- Values shorter than 6 bytes are never redacted, here as everywhere in
  Loomux (`credentials.RedactValues`): replacing them would mangle
  ordinary text.
- A process's identity is its start time. Linux's (`/proc`, in clock
  ticks, with the boot id) is exact; BSD's and macOS's (`ps -o lstart`)
  is to the second, so a process that took the run's pid within the
  second the run ended in, before `rc` was written, would pass for it.
- A run given up on leaves its directory holding only the `abandoned`
  mark, which nothing removes yet.
