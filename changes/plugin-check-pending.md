### Fixed

- A plugin whose check has no verdict yet (the Kubernetes plugin with
  `require_network_policy`, while its isolation canary is still running)
  is asked up to three more times, for about a minute in all, instead of
  being left in status `error` until someone enables it. If it still has
  no verdict, the reason says what it is waiting for. Meanwhile an
  enable, disable or uninstall of that plugin waits. An upgrade still
  asks the new version only once.
- A plugin check whose request was canceled is recorded as failed. Its
  instance was stopped, but the plugin could still be listed as installed.
- Shutting down no longer waits for a plugin's check (an upgrade's
  excepted), and no longer marks a plugin `error` because the shutdown
  interrupted its check.
