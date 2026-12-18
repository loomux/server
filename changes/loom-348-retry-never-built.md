### Fixed

- **Retry** on a machine whose create failed no longer answers `not_found` (LOOM-348). When the plugin never built the machine, or no longer has it, `POST /api/v1/targets/{id}/recreate` now makes it, as Start does, with the plugin's configured image and the size asked for, keeping the machine's id, key and pinned host key.
