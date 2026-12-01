### Fixed

- A dispatch that fails in routing (the primary model failed or timed
  out and, if one is configured, the escalation model too) now fails with
  its own error class, `routing_failed`, instead of `internal`/`wait_failed`
  (LOOM-319). Its API body also carries `agent_turn_started: false`: this
  dispatch started no agent turn, so clients can point at the routing
  model's provider instead of a session. A dispatch cancelled or timed out
  while routing keeps its own class.
