# Installing Loomux (LOOM-128)

A fresh deployment from nothing: what to prepare, how to configure and
run the server, and how to check it works. The reference behind each
step is linked; this page is the order to do them in.

**Just trying it?** The [quickstart](../quickstart.md) runs everything on
one Docker host, with a machine Loomux creates for you, in about 10
minutes on a fast connection, and needs none of the SSH, TLS or
Kubernetes setup below.

Loomux is one process, `loomuxd`, shipped as the image
`ghcr.io/loomux/server` (public). It serves the web client and the API
on one port, keeps its state in one SQLite file, and reaches the
machines agents run on over SSH. It's single-user: one password.

## 1. What you need

- **A host for the server.** Any container runtime: Kubernetes (the
  layout the author runs is below; the manifests themselves aren't
  published), Docker Compose (the [quickstart](../quickstart.md)'s
  `deploy/quickstart/compose.yaml`) or plain Docker. It needs a
  persistent volume for the database and outbound HTTPS to your
  router-model API.
- **Somewhere for agents to run**, either or both of:
  - **your own hosts:** reachable from the server over SSH, with `tmux`
    and the agent CLIs (Claude Code ≥ 2.1.0, Codex ≥ 0.150.0) installed
    **and logged in** as the target user. Prepare them with
    [`targets.md`](targets.md);
  - **machines Loomux creates:** a container per machine on a Docker
    host, or a pod per machine on Kubernetes, through the bundled
    target-provider plugins ([`plugins.md`](plugins.md)). They run
    `ghcr.io/loomux/agent`, which carries tmux and the agent CLIs; you
    sign the agents in once per machine.
- **A router model:** any OpenAI-compatible chat endpoint (base URL,
  API key, model name), plus optionally a second, escalation one. See
  the router section of [`container.md`](container.md#configuration).
- **HTTPS in front.** `loomuxd` speaks plain HTTP; put a reverse proxy or
  ingress that terminates TLS in front of it, and have it set
  `X-Forwarded-Proto: https` (Traefik, nginx and Caddy do by default):
  `loomuxd` sends `Strict-Transport-Security` only then. It sets its own
  `Content-Security-Policy`, `X-Frame-Options` and related headers; the
  proxy shouldn't override them.
- **An authenticating proxy with multi-factor login, or nowhere public.**
  Loomux has no multi-factor authentication of its own: one password
  protects everything, and a session token can act on every registered
  target. Keep `loomuxd` off the internet — behind a VPN or tailnet at
  most — and if it must be reachable from outside, put an authenticating
  proxy with multi-factor login in front of it. The README's
  [Security section](../../README.md#security) has the full model.
- Optional: an [ntfy](https://ntfy.sh) server and topic for
  notifications; Prometheus for metrics.

## 2. Pick a version

Releases are listed at <https://github.com/loomux/server/releases>.
Each is an image tag, `ghcr.io/loomux/server:X.Y.Z` (for example
`0.4.0`); `:sha-<short commit>` names the commit's first published
build, which can be a patch build distinct from a later MINOR build.
From 0.4.0 on, each curated minor release is a full GitHub release marked latest;
patches are pre-releases. Pin one, by digest if you can; don't run
`:main`. Versioning is explained
in [`../release/versioning.md`](../release/versioning.md).

## 3. Make the secrets

Keep these in your secret store (a Kubernetes Secret, ideally encrypted
at rest, e.g. with SOPS). Never put them in a ConfigMap or the image.

| Variable | What it is | How to make it |
|---|---|---|
| `LOOMUX_AUTH_PASSWORD_HASH` | bcrypt hash of the one login password | `echo -n 'your password' \| docker run --rm -i ghcr.io/loomux/server:X.Y.Z -hash-password` |
| `LOOMUX_MASTER_KEY` | AES-256 key for the credential vault: 32 random bytes, base64. **Required**: without it every agent dispatch fails ("resolve credentials"), and run_command output and notification summaries are withheld, even with an empty vault (agents mostly use their own logins on the targets; API keys and tokens for them go in through `/api/v1/credentials`) | `head -c 32 /dev/urandom \| base64` |
| `LOOMUX_ROUTER_PRIMARY_API_KEY` | the router model's API key: the bootstrap; once running, Settings can store another key and model over it, and rotate them, without a redeploy ([`router-settings.md`](../design/router-settings.md)) | from your provider |
| `LOOMUX_ROUTER_ESCALATION_API_KEY` | (optional) the escalation model's key | from your provider |
| `LOOMUX_NTFY_TOKEN` | (optional) ntfy publish token | from your ntfy server |

**Keep a copy of `LOOMUX_MASTER_KEY` with your backups.** Credentials
in the vault are encrypted with it; without it a restored database's
vault (and router keys stored through Settings, which then fall back to
these env ones) can't be read, and there's no way to change the key in place
(see [`operations.md`](operations.md#rotating-secrets)).

The SSH key and `known_hosts` for reaching targets are a separate
Secret, mounted as files: see [`ssh.md`](ssh.md).

## 4. Configure

Non-secret settings go in the environment (a ConfigMap). The full list,
with defaults, is in [`container.md`](container.md#configuration). The
ones a fresh install sets:

```
LOOMUX_DB_PATH=/data/loomux.db          # on the persistent volume (image default: /var/lib/loomux/loomux.db)
LOOMUX_ROUTER_PRIMARY_PROVIDER=openai     # or anthropic (Claude's native API)
LOOMUX_ROUTER_PRIMARY_BASE_URL=https://…/v1   # not needed for anthropic
LOOMUX_ROUTER_PRIMARY_MODEL=…            # e.g. claude-haiku-4-5 with anthropic
LOOMUX_PUBLIC_URL=https://loomux.example # links in notifications
# optional
LOOMUX_ROUTER_ESCALATION_PROVIDER=…      # the escalation tier fully, or none of it
LOOMUX_ROUTER_ESCALATION_BASE_URL=…
LOOMUX_ROUTER_ESCALATION_MODEL=…         # e.g. claude-sonnet-5-5 with anthropic
LOOMUX_NTFY_URL=https://ntfy.example
LOOMUX_NTFY_TOPIC=loomux
LOOMUX_METRICS_ADDR=:9090                # default is loopback only
```

Web client updates in place (`LOOMUX_WEB_UPDATES`): `off`, `attested`
(install the newest bundle loomux/web's CI built on main, verified by
its build-provenance attestation) or `pinned` (the bundle loomux/server's main
pins in `deploy/web-ref` and `deploy/web-sha256`). Unset, it's `attested` if
`LOOMUX_WEB_RELEASES_TOKEN` is set and `off` otherwise. The bundles
come from `LOOMUX_WEB_RELEASES_REPO` (`loomux/web`), and `pinned` reads
the pin from `LOOMUX_WEB_PIN_REPO`'s main (`loomux/server`); change them
only for a fork. A production
install normally sets `LOOMUX_WEB_UPDATES=off`, so the UI changes only
with the server image ([`container.md`](container.md)).

## 5. Run it

The image runs as uid 10001 with a read-only root filesystem if you
like; it needs these writable paths:

| Path | Why | Volume |
|---|---|---|
| directory of `LOOMUX_DB_PATH` (default `/var/lib/loomux`; the test instance mounts `/data`) | the database, and pre-migration snapshots if your setup takes them | **persistent** |
| `LOOMUX_WEB_BUNDLES_DIR` (default `web-bundles` beside the database) | web client bundles installed in place | **persistent** (the same volume) |
| `/tmp` | SSH ControlMaster sockets | `emptyDir` |
| `/home/loomux/.ssh` | the SSH Secret is copied here at start | `emptyDir` |

Container ports: 8080 (HTTP, web + API), 9090 (metrics, if enabled).
Probes: liveness, readiness and startup all on `GET /api/v1/health`
(unauthenticated: database and router model; details in
[`container.md`](container.md#health-probes-loom-105)). Any other
non-API path answers 200 with the web client, so don't probe one of
those.

**Reaching targets.** Targets on a Tailscale tailnet are reached
through a userspace Tailscale sidecar exposing a SOCKS5 proxy, with
the SSH config using it as `ProxyCommand` (no `NET_ADMIN`, no
`/dev/net/tun`). See [`ssh.md`](ssh.md). Targets on a routable network
need no sidecar.

**Kubernetes.** One replica only (SQLite, and in-memory state such as
offers awaiting a yes): `replicas: 1`, `strategy: Recreate`. A working
set of manifests (namespace, PVCs, ConfigMap, Deployment with the
Tailscale sidecar, Service, backups, ServiceMonitor and alert rules) is
what the author's test instance runs. Those manifests live in a
private infrastructure repository and aren't published, so write your
own from this layout:

```
00-namespace.yaml          namespace
10-loomuxd-data.yaml       PVC for /data
10-loomuxd-backup.yaml     PVC for nightly backups
10-tailscale-state.yaml    PVC for the sidecar's state
20-loomuxd-config.yaml     ConfigMap (section 4)
30-loomuxd.yaml            Deployment: init container (pre-migration
                           snapshot), loomuxd, Tailscale sidecar
40-loomuxd.yaml            Service + ingress
50-servicemonitor.yaml     Prometheus scrape
51-prometheusrules.yaml    alerts
60-backup-cronjob.yaml     nightly online SQLite backup
secrets/                   SOPS-encrypted Secrets (section 3, SSH)
```

**Docker Compose on one host**, with machines Loomux makes on the same
Docker engine and no SSH host to prepare: the
[quickstart](../quickstart.md).

**Plain Docker**, with your own SSH targets:

```
docker run -d --name loomuxd -p 8080:8080 \
  -v loomux-data:/var/lib/loomux \
  --env-file loomux.env \
  -v "$PWD/ssh:/etc/loomux/ssh:ro" \
  ghcr.io/loomux/server:X.Y.Z
```

Mount the volume at the image's own `/var/lib/loomux` and keep the
default `LOOMUX_DB_PATH`: that directory belongs to uid 10001, and
Docker copies its ownership into a fresh named volume. A volume
mounted at a path the image doesn't have (say `/data`) comes up owned
by root and `loomuxd` can't create the database. The files under
`./ssh` must be readable by uid 10001 (the entrypoint copies them).
Plain Docker takes no pre-migration snapshots (on Kubernetes the
test instance's init container does): copy the database off the
volume yourself before an upgrade.

## 6. Check it

1. `curl https://loomux.example/api/v1/version` →
   `{"server_version":"X.Y.Z (web A.B.C)","api_version":"v1"}`.
2. `curl https://loomux.example/api/v1/health` →
   `{"status":"healthy",…}`.
3. Open the web UI, log in with the password from section 3.
4. **Machines → Register machine** for one of your hosts: name, host,
   user (and its policy: purpose, allowed agents, whether new work
   needs a confirmation). The health probe reports whether SSH, tmux
   and the agent CLIs are there. Or **Plugins**, then **Machines →
   Create a machine**, for one Loomux makes.
5. **New conversation**: ask something answerable directly, then
   "run \`hostname\` on <target>" (runs at once and replies with the
   output), then a small agent task ("in a new workspace demo, create
   hello.txt containing hi").
6. If you set ntfy up, a turn that took longer than 30 s notifies.

## 7. Then

- Set up backups and **try a restore once**: [`backup-restore.md`](backup-restore.md).
- Day-to-day operation: [`operations.md`](operations.md).
- From a terminal: [`loomux`, the terminal client](https://github.com/loomux/tui),
  is in development and not usable yet: its
  [README status](https://github.com/loomux/tui/blob/main/README.md#status)
  says what works so far, and its pinned server versions are in
  [Server versions](https://github.com/loomux/tui/blob/main/README.md#server-versions).
  Its [install page](https://github.com/loomux/tui/blob/main/docs/install.md)
  is for when 0.1.0 ships with `loomux login`: it covers the release
  binaries (checksum and build-provenance attestation check) and
  `go install`.
