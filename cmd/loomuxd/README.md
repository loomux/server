# loomuxd

The Loomux server process. A thin wrapper around `app.Build` (the domain
layer — see `app/README.md`) and `api.NewServer` (the client-facing HTTP
surface — see `api/README.md`, including its auth design and known gaps).

```sh
# print the server's own release version and exit (design spec §10 axis 4)
loomuxd -version

# generate a bcrypt hash for LOOMUX_AUTH_PASSWORD_HASH (standalone; no
# other config needed)
echo -n 'my password' | loomuxd -hash-password

# default: start the HTTP server and block until SIGINT/SIGTERM
LOOMUX_ROUTER_PRIMARY_BASE_URL=... LOOMUX_ROUTER_PRIMARY_API_KEY=... LOOMUX_ROUTER_PRIMARY_MODEL=... \
  LOOMUX_AUTH_PASSWORD_HASH=... \
  loomuxd

# debugging only: dispatch one message directly, bypassing HTTP/auth entirely
loomuxd -message "hello"

# a client of a running server (LOOM-316): which agent CLIs are signed in
# where, and opening one's sign-in to attach to. LOOMUX_URL (default
# http://127.0.0.1:8080) and LOOMUX_TOKEN (a session token from
# POST /api/v1/login)
loomuxd agents status [-target NAME|ID] [-refresh]
loomuxd agents sign-in -target NAME|ID -agent TYPE [-restart] [-wait DURATION]
loomuxd agents sign-in -close -target NAME|ID -agent TYPE
```

`sign-in` prints the login URL, how to attach and how to re-read the pane
if the URL scrolls off, then waits (default 3m; `-wait 0` skips) and
reports whether the agent signed in. A problem already recorded when the
sign-in opened isn't reported as a new failure, and an agent that was
already signed in (`-restart`) isn't reported signed in: the CLI says it
can't tell when the new login finishes.

`loomuxd agents` only calls the HTTP API (`docs/design/agent-sign-in.md`);
it never opens the database, so it is safe beside a running server.

Build a release with a real version baked in (see `version/README.md`):
`go build -ldflags "-X github.com/Loomux/server/version.Version=1.2.3" ./cmd/loomuxd`
— without it, `-version` prints `dev`.

`loomuxd` itself only ever speaks plain HTTP — the assumed deployment is
a reverse proxy (or an overlay network like Tailscale) in front
terminating TLS. See `api/README.md`'s Design section for why, and for
the other security/deployment decisions confirmed with the user before
this shipped.

`-conversation` pins the conversation ID used with `-message` (default: a
freshly generated one per process start).

## Configuration

All via environment variables:

```
# app.LoadConfig — the domain layer
LOOMUX_DB_PATH               SQLite file path (default: loomux.db)
LOOMUX_MARKER_DIR             completion-marker directory (default: completion's own package default)
LOOMUX_MASTER_KEY             base64 AES-256 key for the credential vault (optional; a startup
                               warning is printed if unset, since credential operations will then fail,
                               and with them routing chat messages, which are redacted against the vault)
LOOMUX_REAP_IDLE_THRESHOLD    idle reaper threshold, time.ParseDuration syntax (default: 24h)
LOOMUX_REAP_INTERVAL          idle reaper sweep interval, time.ParseDuration syntax (default: 1h)
LOOMUX_TARGET_PROBE_INTERVAL  how often every target's health is probed (default: 5m; LOOM-86)
LOOMUX_PLUGINS_SEED           plugin instances declared as JSON (inline or a file path), secrets by env/file
                               reference only; applied at startup (LOOM-219, docs/deploy/plugins.md)
LOOMUX_PLUGINS_SEED_DRY_RUN   true: only log what the seed would do (default: false)
LOOMUX_MACHINE_IDLE_STOP      stop a persistent plugin-created machine idle this long; the next request
                               starts it again (default: off; LOOM-217)
LOOMUX_PLUGIN_DIGESTS         pinned sha256 digests of plugin-directory executables (sha256:<hex>, comma or
                               space separated; LOOM-218)
LOOMUX_PLUGIN_SIGNERS         GitHub Actions workflow URIs whose Sigstore build provenance vouches for a
                               plugin-directory executable (comma or space separated; LOOM-218)
LOOMUX_PLUGIN_TRUSTED_ROOT    a Sigstore trusted_root.json (default: Sigstore's public-good root, via TUF)
LOOMUX_PLUGIN_ALLOW_UNSIGNED  true: install and run unverified plugin-directory plugins (default: false)
LOOMUX_TURN_RETENTION         how long per-turn transcripts are kept (default: 720h; 0 keeps them; LOOM-122)
LOOMUX_LOG_LEVEL              debug | info | warn | error (default: info); structured JSON on stderr
                               for routing decisions, provisioning and dispatch (LOOM-63)
LOOMUX_NTFY_URL / _TOPIC      ntfy server and topic for turn notifications (LOOM-102); both or
                               neither — unset turns notifications off
LOOMUX_NTFY_TOKEN             ntfy access token (optional)
LOOMUX_NOTIFY_EVENTS          which to notify: done,failed,needs_you (default: all three)
LOOMUX_NOTIFY_MIN_DURATION    skip turns quicker than this (default: 30s)
LOOMUX_PUBLIC_URL             where the web client is served, for notification links (optional)

LOOMUX_ROUTER_PRIMARY_PROVIDER / _BASE_URL / _API_KEY / _MODEL       (required — see router/llmrouter;
                                                                      provider openai (default) or anthropic,
                                                                      base URL optional for anthropic)
LOOMUX_ROUTER_ESCALATION_PROVIDER / _BASE_URL / _API_KEY / _MODEL    (optional, all-or-nothing)

# api.LoadConfig — the HTTP/auth layer (only read in the default server mode,
# and before anything is built: a bad value stops the server before the
# plugin and machine seeds run)
LOOMUX_AUTH_PASSWORD_HASH    bcrypt hash of the single v1 user's password (required — see loomuxd -hash-password)
LOOMUX_HTTP_ADDR             address to listen on (default: :8080)
LOOMUX_SESSION_TTL           sliding-expiration window, time.ParseDuration syntax (default: 720h / 30 days)
```
