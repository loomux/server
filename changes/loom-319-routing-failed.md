### Fixed

- A dispatch that fails in routing (both the primary and the escalation
  model failed or timed out) now fails with its own error class,
  `routing_failed`, instead of `internal`/`wait_failed` (LOOM-319). Its
  API body also carries `agent_turn_started: false`: no agent turn ran and
  there is no session to check, so clients can point at the routing
  model's provider instead.
