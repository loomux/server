### Fixed

- A plugin whose check has no verdict yet (the Kubernetes plugin with
  `require_network_policy`, while its isolation canary is still running)
  is asked again for about a minute instead of being left in status
  `error` until someone enables it. If it still has no verdict, the
  reason says what it is waiting for.
- A plugin check whose request was canceled is recorded as failed. Its
  instance was stopped, but the plugin could still be listed as installed.
- Shutting down no longer waits for a plugin check under way.
