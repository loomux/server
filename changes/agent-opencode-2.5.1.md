### Fixed

- The agent image (`ghcr.io/loomux/agent`) runs opencode 2.5.1, so the
  opencode agent type (LOOM-301) runs on machines the Kubernetes and
  Docker plugins make. It had opencode 1.18.35, below the type's 2.5.1
  floor, so an opencode dispatch there failed as too old. opencode 2 is
  installed from its npm package `@opencode/cli`; `opencode-ai` stopped
  at 1.x.
