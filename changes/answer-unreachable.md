### Fixed

- Answering an agent's prompt when its machine can't be reached no longer gives up on the agent. The answer fails with "target unreachable" and the prompt stays, so it can be answered once the machine is back. If the connection drops while the answer is being typed, the task still fails. If the machine never comes back, cancel the task (`POST /api/v1/tasks/{id}/cancel`) and start a new conversation. Until then the task counts as active, and a machine made by a plugin can't be stopped, recreated or destroyed.
