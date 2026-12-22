### Added

- `GET /api/v1/stream`, one event stream about every conversation (LOOM-323). It carries
  `conversation_holds` (`conversation_id`, `held_by`, `watchers`) when who drives a conversation from a
  terminal, or how many watch it, changes. A client showing the conversation list can keep its rows
  current on one connection, without waiting for its next refresh. The conversation's own stream is
  unchanged.
