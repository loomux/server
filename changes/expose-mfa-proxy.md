### Changed

- The install guide tells you to put TLS in front of `loomuxd`, but TLS
  alone doesn't make exposing it safe: it now also says to keep the
  server off the internet — behind a VPN or tailnet at most — or to put
  an authenticating proxy with multi-factor login in front of it,
  matching the README's Security section.
