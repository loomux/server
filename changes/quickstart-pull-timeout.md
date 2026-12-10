### Fixed

- The quickstart says that a new machine gets 10 minutes, the agent image
  download included, so on a connection slower than about 10 Mbit/s the
  machine goes to `error` with `unavailable: cancelled`; its
  troubleshooting says how to download the image by hand and have the
  machine made again. Its timings no longer imply a 5 Mbit/s connection
  works unattended (LOOM-315).
