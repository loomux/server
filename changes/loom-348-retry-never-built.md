### Fixed

- **Retry** on a machine whose create failed no longer answers `not_found` (LOOM-348). When the plugin never built a machine in `error`, `POST /api/v1/targets/{id}/recreate` now makes it, as Start does, with the plugin's configured image and the size asked for, keeping the machine's id, key and pinned host key.
- The Kubernetes and Docker plugins' create, when it finds a machine's pod or container but not its record (deleted by hand), now makes that pod or container again from the spec, instead of keeping the old image and size running (LOOM-348). Kubernetes keeps a pod that already matches; Docker keeps the container's port, so the machine's address stays the same.
