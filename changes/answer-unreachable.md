### Fixed

- Answering an agent's prompt when its machine can't be reached no longer gives up on the agent. The answer fails with "target unreachable" and the prompt stays, so it can be answered once the machine is back. If the connection drops while the answer is being typed, the task still fails. If the machine never comes back, start a new conversation.
