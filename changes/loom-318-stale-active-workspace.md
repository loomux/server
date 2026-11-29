### Fixed

- A workspace no longer stays `active` once its sessions are gone
  (LOOM-318). A session that ended without a task ending (idle-reaped,
  killed, its target's tmux server gone, the target rebooted) left its
  workspace `active`, so archiving it answered 409 "the workspace is
  active" with nothing running. Archiving an `active` workspace now asks
  its target: it archives when none of its open tasks' sessions runs, and
  is refused (409, naming the task) while one does, or (409, saying so)
  while the target can't be reached to check. The idle reaper's sweep
  sets such workspaces `idle` too.
