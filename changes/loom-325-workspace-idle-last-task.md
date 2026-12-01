### Fixed

- A task's end no longer sets its workspace `idle` while another task in
  it is still open (LOOM-325). Completing, finishing or failing one task
  (including the router retiring a duplicate task) set the workspace
  `idle` with an agent still running in it. It now goes `idle` only when
  no task in it is open (running, awaiting input, needs attention or
  taken over, and not reaped), checked in the same transaction as the
  write, so tasks ending at once set it `idle` once, at the last end.
