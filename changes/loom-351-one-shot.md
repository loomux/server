### Added

- A dispatch can ask for a one-shot run (LOOM-351): `one_shot: true` on
  `POST /api/v1/dispatch` runs the agent headless for that one message
  (`claude -p`, `codex exec`) in the workspace, its prompt on stdin from
  a file (never on the command line, no terminal), no pane
  and a 30-minute limit, for reviewers and other single-answer runs. Its
  stdout is the reply and is kept on the task (`output`, kind `one_shot`,
  at most 128 KiB, secrets redacted). It never touches the conversation's
  open agent. attach-info and takeover answer `409` `no_pane` for it. A
  persona and the target's `agent_args` pins apply as for a pane.
  Migration 00041 rebuilds the tasks table to take the new kind.
