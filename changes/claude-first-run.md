### Fixed

- The first Claude Code task on a machine where only Loomux's sign-in was used no longer fails as "not signed in". Claude Code opened at its first-run theme screen, which that sign-in doesn't mark as seen. Before each launch, Loomux now also sets `hasCompletedOnboarding` in the target user's `~/.claude.json`, next to the workspace trust it already sets there. `pre_trust: false` in `LOOMUX_AGENT_PROFILES` turns off both (`docs/deploy/targets.md`).
