### Changed

- Agent sign-in no longer loses its login URL on attach (LOOM-317): the
  `loomux-signin-<agent type>` tmux session is created 80x24 instead of 220x50, so attaching from
  a terminal at least 80 columns wide can't scroll the URL off the top; for a narrower one the URL
  is returned out of band. `POST /api/v1/targets/{id}/agents/{agent_type}/sign-in` now returns
  the URL the CLI printed (`sign_in.login_url`: only an https URL on the agent's own login hosts,
  never stored or logged) and a `capture_command` that prints the whole pane again.
  `loomuxd agents sign-in` prints the login URL; it and `status` both print the capture command
  next to the attach command, along with "the code won't echo as you type it: paste it once, then
  press Enter".
- `loomuxd agents sign-in` waits after opening the sign-in (default 3m, `-wait 0` doesn't) and
  reports the state change instead of silence: signed in, still waiting, or failed (LOOM-317).
  A problem already recorded when it opened isn't taken for a new failure, and an agent already
  signed in (`-restart`) isn't reported signed in early.
