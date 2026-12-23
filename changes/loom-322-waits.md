### Added

- The server records when each conversation waited on you (LOOM-322): an offer, an agent's prompt, an
  agent waiting for a reply, a failed turn. `GET /api/v1/waits?from=&to=` lists the waits that have ended,
  with their real start and end and how they ended, so a client can show past days. A reply counts as the
  answer even if the agent's idle session had been closed by then. A waiting task, and
  its conversation's list row, say `waiting_since`. Waits from before the upgrade aren't listed;
  `recorded_since` in the response says from when the list is complete. They are kept for
  `LOOMUX_EVENT_RETENTION`.

### Fixed

- Closing an idle agent session no longer moves its task's `updated_at`, which made "waiting for your
  reply" look newer than it was (LOOM-322).
- When a deletion leaves an older waiting task as its conversation's newest, it waits from then, not from
  its first wait (LOOM-322).
