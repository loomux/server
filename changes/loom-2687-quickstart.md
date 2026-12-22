### Fixed

- The quickstart's commands work when pasted into zsh: a trailing `#`
  comment there is not a comment, so the README's lines left
  `LOOMUX_VERSION` empty and no `.env` was written, and the guide's stop
  and start commands failed.
- The quickstart names 0.5.0, and its troubleshooting matches it: the
  agent image download has up to 30 minutes, and **Retry** makes a
  machine whose create failed.
