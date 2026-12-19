### Fixed

- `loomuxd` checks the API settings before it builds anything (LOOM-349). A start with a missing or invalid `LOOMUX_AUTH_PASSWORD_HASH` (or another bad API setting) now exits before the plugin and machine seeds run. Before, it installed seeded plugins and made seeded machines first, then exited, and kept doing so on every restart.
- A seeded plugin or machine is recorded as the seed's in the same step that makes it (LOOM-349). A server that stopped between the two used to leave it marked as made outside the seed, so the seed never updated or pruned it.
- The container entrypoint no longer prints its SSH line for `-hash-password`, `-version`, `-help` or `agents`, however they appear among `loomuxd`'s flags. Without `/etc/loomux/ssh`, a server start now says that plugin machines (Docker, Kubernetes) and targets with a Loomux-managed key don't need it, instead of "local targets only" (LOOM-349).
