### Fixed

- The quickstart's `.env` lines (README and `docs/quickstart.md`) don't
  write `.env` when the password hash is empty, as it is when the server
  image download fails, and say to run them again; before, they wrote an
  empty `LOOMUX_AUTH_PASSWORD_HASH` and the server restarted in a loop.
  The quickstart's troubleshooting names that log line and how to start
  clean (LOOM-315).
