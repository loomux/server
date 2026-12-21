# Target providers as plugins: dedicated agent machines on demand (LOOM-178)

**Status:** revised draft for approval, 2026-10-08 (revision 2: a plugin system, per the user's feedback
through the orchestration workspace; revision 1 is in this file's history) · **Ticket:** LOOM-178,
the first step of epic LOOM-177 · **Sub-issues it must leave startable:** LOOM-179
Kubernetes plugin (#146), LOOM-180 Docker plugin (#147)
**Builds on:** LOOM-138 managed SSH keys, pins and the in-process agent (`docs/design/target-onboarding.md`,
merged as #280, #294, #301); LOOM-141 local targets off in the image; LOOM-114 host-key pinning; LOOM-89/90
target policy and confined provisioning; LOOM-86 target health; LOOM-118's Sigstore verifier.

## Why

A target is a machine Loomux runs agents on. There are two ways to get one:

1. **Register a host you already use**: a laptop, a PC, a VPS, a work server. This is the LOOM-138 path
   (scan the host key, pin it, authorize the Loomux key, test) and it stays the primary, plugin-free way
   most targets come to exist. Nothing in this document changes it.
2. **Create a machine on the infrastructure Loomux itself runs on**, for work the user doesn't want on their
   own devices, and as the replacement for the `local` target LOOM-141 turned off in the image (an agent
   there runs as loomuxd's own user and can read its database, vault key and SSH keys). This needs
   infrastructure credentials and infrastructure-specific code, so it is **opt-in per deployment, as a
   plugin**: a Kubernetes plugin makes a pod per target, a Docker plugin a container per target; later ones
   can make Proxmox or libvirt VMs, or cloud VPSs. A created machine has its own user, filesystem, network
   identity and resource limits, and is registered as an ordinary managed remote target, so everything
   upstream of the target (orchestrator, completion markers, probes, the orphan sweep, attach) is unchanged.

This document designs the plugin system (§1), what a created machine is and how it becomes a target (§2),
the agent image that runs in it (§3), the threat model (§4), the API and UI (§5–§7), the two first-party
plugins (§8, §9) and a third's design (§9a, Proxmox VE), what the cluster needs (§10), the PR plan and tests (§11, §12), and the open questions
with recommendations (§13, §14).

## What main has today (read at `397632d`, rebased onto `f1f7b74`)

- **Targets** are `local` or `remote` (`registry.Target`). A remote target is reached by exec'ing `ssh`
  (`targets/remote.go`), in one of two modes: `config` (the mounted `~/.ssh/config`) or **managed** (LOOM-138:
  a Loomux-generated ed25519 key served by a read-only in-process agent, `-F /dev/null`, a pin required before
  any connection, `LOOMUX_SSH_PROXY` relayed by loomuxd itself unless `ssh_proxy: none`). TEST already runs
  managed targets (host-b, host-a).
- **Workspaces** are directories under a target's `workspace_root` (`$HOME/loomux-workspaces` by default),
  provisioned by a Go-built POSIX script that confines the resolved path to the root (LOOM-90, LOOM-153).
- **Agents** are launched per turn with everything on the command line (`agents/`, `router.launchAgent`);
  vault credentials are injected as env vars at launch; completion is a marker file under the target user's
  `$HOME/.cache/loomux/completion-markers`; Claude Code's folder trust is pre-set by a small Python script on
  the target, so `python3` must be there.
- **Health** (LOOM-86) probes every target on a timer (`tmux -V`, disk free, agent CLIs and their sign-in
  state); the **orphan sweeper** (LOOM-93) kills `loomux-*` sessions no task owns after 24 h.
- **Secrets at rest**: the vault's values and the managed SSH private keys are AES-256-GCM under
  `LOOMUX_MASTER_KEY` with the row id as additional data (`registry/sqlite/crypto.go`); the API never returns
  them. LOOM-185 added the router's own provider keys, set and rotated from Settings and stored the same
  way. Plugin configuration secrets follow the same rule.
- **Signed artifacts**: LOOM-118 verifies the web bundle's GitHub build-provenance attestation against
  Sigstore's trust root (`webbundle/attest.go`, `sigstore-go`), pinned to one workflow identity. The same
  verifier applies to plugin artifacts.
- **The image** (`Dockerfile`, Alpine, uid 10001) is deployed by the cluster's manifests
  (`services/base/loomux`, `loomux-prod`): one Deployment with a userspace Tailscale sidecar (SOCKS5 on
  `127.0.0.1:1055`), a Ceph RBD PVC for the database, `fsGroup: 10001`, seccomp `RuntimeDefault`, no
  ServiceAccount of its own. The cluster is Talos Linux, Kubernetes v1.33, Ceph RBD (`ceph-rbd-sc`), Flux.
  The cluster is checking which CNI it runs and whether NetworkPolicy is enforced; the orchestration workspace forwards
  the answer (it affects §4 and recommendation 12).
- **The API v1 contract** is additions-only from 1.0 (`api/testdata/api-v1-contract.txt`); `GET
  /targets/{id}` and `POST /workspaces` are listed as addable later (freeze review, section E).
- **Migrations** go up to `00027_router_settings`; the next free number is `00028`.

## The model in one picture

```
 Machines (targets)
 ├── registered hosts ─── LOOM-138 wizard (scan, pin, authorize, test) ─────────────── plugin-free
 └── created machines ─── a target-provider plugin: create / start / stop / recreate / destroy
                                      │
   loomuxd, the HOST ◄── JSON-RPC over stdio or a unix socket ──► the PLUGIN process (kubernetes, docker, …)
   owns every registry row; generates the managed key          holds the infrastructure credentials;
   and the machine's host key; pins it before contact;          makes the pod / container from the agent
   validates everything the plugin says; probes over SSH        image; injects authorized_keys + host key
                                      │
   the machine: sshd on 2222 as user "agent", /data for work and home
   ─► an ordinary managed remote target: dispatch, markers, health, sweep, attach — all unchanged
```

## 1. The plugin system

### 1.1 What a plugin is

A plugin is a **separate program** loomuxd starts or connects to, described by a **manifest**, speaking a
**versioned protocol** (§1.3). The host drives it; a plugin never calls into loomuxd (no "give me a secret",
no database access), so the host's trust boundary is the protocol's input validation plus what the plugin was
given: its own configuration, and the bootstrap material for one machine at a time. In v1 the only capability
a plugin can declare is **target provider** (`targets.*`, §1.9); the framework is capability-agnostic so later
ones (a notifier, a credential source) reuse it without a second plugin mechanism.

First-party plugins live in this repo (`plugins/kubernetes`, `plugins/docker`), are built, tested, signed and
published with the server, and are **bundled in the loomuxd image** so installing one is a product action,
not a deployment change. A third-party plugin is any program with a manifest that speaks the protocol,
placed where the host looks (§1.8).

Principles the rest of this section follows:

- The host owns all registry state (targets, workspaces, environments); the plugin owns infrastructure
  objects, labelled with the instance id so it only ever touches its own.
- A plugin receives only what it needs: its configuration at start, the bootstrap material of one machine on
  `targets.create`. Never the vault, never the managed private keys, never another machine's material.
- Everything a plugin returns is untrusted input: addresses must pass the managed-mode host grammar, statuses
  must be from the fixed list, strings are bounded and shown as plain text.
- Credentials for the infrastructure belong to the plugin, stored by the host encrypted (§1.5) and handed
  over on the private channel at start; in the sidecar form (§1.8) they are mounted into the plugin's
  container only and the host never sees them.

### 1.2 Packaging and distribution: the decision

| | **A.** compiled into loomuxd, behind an enable switch | **B.** out-of-process, first-party binaries bundled in the image, run as subprocesses | **C.** out-of-process as a sidecar container (its own image), reached over a unix socket | **D.** downloaded from a registry at install time |
|---|---|---|---|---|
| "Install" in the UI | a switch; the code is always there | a real action: review the manifest, configure, start | configure and connect; the container was added to the deployment | fetch, verify, then as B |
| Infrastructure credentials | in loomuxd's process | in the plugin process, same container and uid as loomuxd (readable by a same-uid process: no boundary) | in the plugin container only (the ServiceAccount token projected there; loomuxd's container has none) | as B |
| Third-party plugins | a PR to this repo | drop a directory on the plugin path | add a container to the deployment | the registry |
| loomuxd's dependency graph | gains client-go / the Docker API | unchanged (each plugin is its own module) | unchanged | unchanged |
| A plugin crash or hang | loomuxd's | isolated, supervised, restarted | isolated; kubelet restarts it | as B |
| Deployment change to adopt | none | none | a sidecar container, a shared socket volume, the token projection | none, plus a registry and a fetch policy |
| Cost | lowest | the protocol, a supervisor, a manifest, bundling | B plus one manifest change per deployment | B plus fetching, caching, a registry format |

**Recommendation: B and C together, with one protocol.** Plugins are out-of-process from v1. First-party
plugins ship three ways from the same build: bundled as binaries in the loomuxd image (so a single-container
or bare-binary deployment installs them from the UI with no deployment change), as signed release assets
(for a bare binary that wants a newer plugin than its image), and as their own container images
(`ghcr.io/loomux/plugin-kubernetes`, `ghcr.io/loomux/plugin-docker`) for the sidecar form. **On Kubernetes the
sidecar form is the recommended production shape**, and the one the cluster should use (§10): it is the only
form in which loomuxd's container never holds the ServiceAccount token, so a compromise of loomuxd's HTTP
surface cannot be turned into arbitrary Kubernetes API calls, only into the protocol's own operations, which
the plugin confines to its labelled objects.

**A is rejected for v1**: its "install" would be a lie, it gives no credential boundary at all, every provider
grows the server's dependency graph and `govulncheck` surface, and a third-party plugin needs a PR here.
**D is deferred**: the host verifies and runs what the operator put on disk or beside it; fetching from a
registry is a later feature, and the signature verification it needs is designed now (§1.6).

The single-binary promise of the core design becomes a **single-image** promise: `ghcr.io/loomux/server`
carries loomuxd and its first-party plugins. A bare `loomuxd` binary works without any plugin, which is the
plugin-free registered-host path.

### 1.3 The protocol: `loomux-plugin/1`

**JSON-RPC 2.0** with `Content-Length` framing (the LSP/MCP convention), over the subprocess's stdio or a
unix socket. Chosen over gRPC because: the host needs no code generation toolchain and no gRPC dependency;
the calls are request/response with polling (a create takes minutes and is modelled as an immediate return
plus `targets.get`), so streaming buys nothing yet; a fake plugin for tests is a tiny program, even a shell
script; and it is the same shape as the MCP servers this ecosystem already runs, so a third-party author
knows it. gRPC (or hashicorp `go-plugin`) would be `loomux-plugin/2` if streaming or non-stdio transports are
ever needed; the manifest names the protocol, so both can coexist.

Methods the host calls (every one has a per-call deadline, 30 s unless noted):

| Method | Purpose |
|---|---|
| `plugin.describe()` → manifest | the handshake; the host refuses a plugin whose manifest differs from the one on disk or whose protocol major isn't `1` |
| `plugin.configure({config, host: {version, instance_id, data_dir}})` | the plugin's configuration, secrets included (the channel is private to the two processes), plus what it needs to label its objects; called at every start and after a config change |
| `plugin.check()` → `{ok, problems: [{code, message}]}` | credentials and reachability: can it list pods in its namespace, does the docker engine answer |
| `plugin.shutdown()` | stop cleanly; the host kills after 10 s |
| `targets.describe({name?})` → `{sizes, persistent_default, egress_options, image, max_environments, environments, for_name?}` | what the UI offers; may change with configuration. With `name` (LOOM-216), a plugin whose offer depends on the machine's name (`sdk.NamedDescriber`) answers for that name and says so in `for_name`; one that can't ignores it and answers without `for_name` |
| `targets.create(spec)` → environment | returns at once with status `creating` or `starting`; idempotent on `spec.id` (§1.9) |
| `targets.get(id)`, `targets.list()` | `list` returns every environment carrying this instance's label, whether or not the host knows it (reconcile, orphans) |
| `targets.start(id)`, `targets.stop(id)`, `targets.recreate(id, spec)`, `targets.destroy(id)` | lifecycle; each idempotent and safe to repeat after a crash (2 min) |
| `targets.health(id)` → `{status, reason, restarts, image_digest}` | the plugin's own view; SSH reachability is the host's probe |
| `targets.attach_commands(id, session, socket)` → `[{via, command, argv?}]` (`argv`, LOOM-269: the same command as arguments to execute directly, with no shell; absent from an older plugin) | the `kubectl exec` / `docker exec` form of attach for a person, onto `socket`: the instance's tmux socket the host runs the machine's sessions on (LOOM-210; absent from an older host, `loomux`) |
| `targets.attach_commands(id, session, socket, read_only: true)` → `{commands: [{via, command, argv}], read_only: true}` (LOOM-272; capability `targets.attach_read_only`) | the same forms for a person who only watches: the exec form ending with exactly `tmux -L <socket> attach -r -t <session>`, so nothing they type reaches the pane. See "Read-only attach" below |

A plugin may send the notification `targets.changed {id, status}` on the same channel; the host treats it as
a hint to poll sooner and never as the truth. The SDK sends it for a plugin that implements `sdk.Notifying`
(`Notifier().TargetsChanged`), through the same writer as its answers so frames never interleave; the host
reconciles that machine 200 ms on, coalescing a burst for one machine into one reconcile, plus one more for hints
that came while it ran (LOOM-213). Being part of `loomux-plugin/1` from the start, it needs no version or
capability: a peer ignores a notification it doesn't handle (it has no id, so there is no answer to miss), a host
from before LOOM-213 reconciles on it without coalescing, and a plugin that never sends it leaves the host to its
periodic reconcile. Errors are JSON-RPC errors with a `code` from a fixed list
(`invalid_config`, `unauthorized`, `not_found`, `quota`, `unavailable`, `internal`) and a `message` safe to
show; the host maps them to its own error classes. Anything else (unknown method, malformed frame, a field
outside its grammar) fails the call and counts against the plugin's health.

**Read-only attach (LOOM-272).** A watch (`tui-client-design.md`, "Watching") must never be handed a command
that can type, and a plugin from before this ignores a parameter it doesn't know. So three things hold, each on
its own enough to keep a writable command from a watcher:

- **The capability.** The host sends `read_only: true` only to a plugin whose manifest declares
  `targets.attach_read_only`. A plugin without it isn't asked, and its machines can't be watched
  (`409 watch_unsupported` from the API, naming the plugin).
- **The plugin's own answer.** The result carries `read_only: true` when its commands answer the request. A
  result without it is used for nothing. In the SDK the read-only commands are a method of their own,
  `sdk.ReadOnlyAttacher.TargetAttachCommandsReadOnly`: a plugin that doesn't implement it fails a `read_only`
  call (`invalid_params`), so it can't answer with its writable commands by default.
- **The host's check.** Of a confirmed answer, the host keeps only commands whose `argv` ends with exactly
  `tmux -L <socket> attach -r -t <session>`, as separate arguments, for the socket and session it asked for
  (`protocol.AttachesReadOnly`; `attach-session` is taken too). A command without `argv`, with the flag
  elsewhere, for another session, or with tmux's part as one shell line, is dropped. The `command` line a
  person is shown is made by the host from that `argv`, not taken from the plugin. With nothing left, or when
  the plugin refuses the request (`invalid_params`, `method_not_found`), the answer is `watch_unsupported`
  and a warning in the log. The check is of the end of the line, against a plugin's mistakes: what runs
  before it is the plugin's own exec form, and a plugin is trusted code whose `argv` clients execute as given.

The bundled Kubernetes and Docker plugins declare the capability. `plugintest` checks all three for any plugin.
Adding the capability is a capability change like any other: a host from before it refuses a manifest that
declares it (unknown capability), so the server is updated first; and an installed instance isn't adopted to
the new version by itself (LOOM-194), it goes to `error` with "changed its capabilities" until it is upgraded.

**Versioning.** The manifest's `protocol` major must equal the host's; a minor the host doesn't know is
tolerated (additions only, the same rule as API v1). `min_host_version` lets a plugin refuse an old host.
Each environment records the plugin version that made it, so an upgrade that can't adopt old environments
can say so instead of breaking them.

### 1.4 The manifest: capabilities, permissions, configuration schema

`plugin.json` beside the executable (or returned by `plugin.describe` for a sidecar):

```jsonc
{
  "name": "kubernetes", "title": "Kubernetes", "version": "0.4.0", "protocol": "loomux-plugin/1",
  "vendor": "Loomux", "homepage": "https://github.com/Loomux/server/tree/main/plugins/kubernetes",
  "description": "Creates a pod per machine in one namespace of the cluster Loomux runs in.",
  "min_host_version": "0.4.0",
  "capabilities": ["targets.create", "targets.stop_start", "targets.recreate", "targets.persistent",
                   "targets.ephemeral", "targets.egress_policy", "targets.attach_commands",
                   "targets.attach_read_only"],
  "permissions": [                                  // what the plugin needs on the infrastructure
    {"scope": "kubernetes", "detail": "create, get, list, watch and delete Pods, PersistentVolumeClaims and Secrets in one namespace; read Pod logs and Events there"},
    {"scope": "network",    "detail": "reaches the Kubernetes API server and the image registry"}
  ],
  "host_requests": [],                              // what it asks of the host: always empty in v1
  "config_schema": {                                // a JSON Schema subset the UI renders as a form
    "type": "object", "required": ["namespace", "storage_class", "agent_image"],
    "properties": {
      "namespace":     {"type": "string", "default": "loomux-agents", "description": "where machines are made; must exist, with the plugin's Role"},
      "storage_class": {"type": "string", "default": "ceph-rbd-sc-delete", "description": "a Delete-reclaim class: a Retain class leaves volumes behind, and the quota allows none of it"},
      "subdomain":     {"type": "string", "default": "loomux-agents", "description": "the headless Service that names machines"},
      "agent_image":   {"type": "string", "x-format": "image-reference"},
      "kubeconfig":    {"type": "string", "x-secret": true, "x-format": "kubeconfig", "description": "leave empty in-cluster (the mounted ServiceAccount is used)"},
      "sizes":         {"type": "object", "additionalProperties": {"type": "object", "properties": {"cpu": {"type": "string"}, "memory": {"type": "string"}, "disk": {"type": "string"}}}},
      "max_environments": {"type": "integer", "minimum": 1, "default": 5}
    }
  }
}
```

- **`version` and `min_host_version` are stamped at build** (LOOM-194, `docs/release/versioning.md`, "Images"):
  the manifest in the tree says `0.0.0-dev`; a release build writes the server's `X.Y.Z` as `version`, its
  `X.Y.0` as `min_host_version` and the agent image the release pins as the `agent_image` default, so the
  bundled binary and the sidecar image of one release can't drift. The host reads `min_host_version` as a
  caret range (under 0.x the same `0.Y` line) and adopts a bundled plugin's new version on its own when its
  capabilities and configuration schema are unchanged.
- **Capabilities** map to UI affordances and host behaviour: no `targets.stop_start`, no Stop button; no
  `targets.ephemeral`, no "Keep data" toggle. The host refuses a method a plugin didn't declare.
- **Permissions** are human-readable declarations for informed consent, shown before install (§6). The
  host cannot enforce what a plugin does with infrastructure credentials, so they are not a sandbox; they
  are what the user agrees to. `host_requests` is the place a future capability would declare what it
  needs from the host, and the host would enforce that; in v1 it must be empty.
- **`config_schema`** is a JSON Schema subset (`object`, `string`, `integer`, `boolean`, `enum`, `default`,
  `required`, one level of nested objects) the web renders as a form. `x-secret: true` fields are stored
  encrypted, never returned, and shown as "set / not set"; `x-format` gives the UI a widget: `ssh-private-key`
  (with a **Generate** button: the host makes an ed25519 key, stores it as the secret and shows the public
  half for the user's `authorized_keys`), `kubeconfig`, `image-reference`, `socks5-url`.
- **Sizes and the image** are also reported at runtime by `targets.describe`, so a plugin can derive them from
  its configuration rather than hard-code them in the manifest.

### 1.5 Lifecycle in the product

| Step | API | What happens |
|---|---|---|
| **Discover** | `GET /api/v1/plugins/available` | the catalog: every manifest found in the bundle directory, the operator's plugin directory, and every sidecar socket (§1.8), with `source` (`bundled`, `dir`, `socket`), `trust` (§1.6), capabilities, permissions, config schema, and whether it is already installed |
| **Install** | `POST /api/v1/plugins {plugin, label, config}` | validates `config` against the schema, encrypts `x-secret` fields (AES-256-GCM under the master key, AAD `plugin:<id>:<field>`, like the LOOM-138/LOOM-185 keys; `503` without a master key), writes the row `installing`, starts or connects to the plugin, runs `describe` → `configure` → `check`; `installed` (or `error` with the problems, the row kept so the config can be fixed). A plugin may be installed more than once with different configuration (two Docker hosts); `label` names the instance and is unique |
| **Configure** | `GET /api/v1/plugins/{id}`, `PUT /api/v1/plugins/{id}/config` | the stored config with secrets as `{"set": true}`; a `PUT` with a secret omitted keeps the stored value, with `""` clears it; then `configure` + `check` again, and `targets.describe` is refreshed |
| **Disable / enable** | `POST /api/v1/plugins/{id}/disable`, `.../enable` | disable stops the process (or disconnects). Its targets **keep working**: they are ordinary managed SSH targets; what stops is lifecycle control (start/stop/recreate/destroy), reconcile and orphan cleanup, and the UI says "plugin disabled" on each. Enable starts it again and reconciles |
| **Upgrade** | `GET /api/v1/plugins` shows `installed_version` and `available_version`; `POST /api/v1/plugins/{id}/upgrade` | a bundled plugin's available version changes with the image; a directory plugin's when the operator replaces it; a sidecar's when its container changes. Upgrade starts the new version beside the old one, runs its handshake and `check`, and only then writes the new version and its configuration to the row and stops the old one. If the new one can't start or fails its check, it is stopped, **the old version keeps running and the row keeps its version**, and the call answers `422` with the reason. If storing it fails, it is stopped likewise and the call answers `500` (LOOM-245). It is refused up front (`409`) if the new manifest drops a capability an environment relies on or its protocol major is unknown. Environments record `plugin_version`; the plugin may refuse to adopt ones from a version it can't read, naming them |
| **Uninstall** | `DELETE /api/v1/plugins/{id}?targets=destroy\|keep` | `409` listing its targets when the parameter is absent and it has any. `destroy`: each target is deleted with the cascade of §5 (the machines included) and then the plugin stops. `keep`: the targets stay as registered managed targets (their environment rows keep the history, with the plugin reference cleared and a reason), the machines keep running wherever they are until someone removes them by hand, and the UI marks them "created by a removed plugin". Then the process stops and the stored secrets are erased |
| **Startup** | — | every `installed` and enabled plugin is started or connected; one that fails goes to `error` with the reason and its targets show it; the rest of loomuxd is unaffected. Reconcile (§1.9) runs once each plugin is up |

Routes join the "admin-only once there are roles" list (freeze review, section D).

### 1.6 Trust model

| Plugin origin | How it is trusted | What the UI shows before install |
|---|---|---|
| **Bundled first-party** (in the loomuxd image) | the same supply chain as loomuxd itself: built by this repo's CI from a reviewed commit, the image pinned by digest in the manifests | "Part of this Loomux release", version, capabilities, permissions |
| **First-party as a release asset or its own image** | signed in CI with GitHub build-provenance attestations; verified at install with the LOOM-118 verifier (`webbundle/attest.go`'s pattern) against Sigstore's trust root, with the identity pinned to `github.com/loomux/server/.github/workflows/image.yml@refs/heads/main` (every patch release is published by the merge's run; a hand-pushed MINOR by `@refs/tags/v0.Y.0`; the agent image by `agent.yml` at the same refs) and the provenance's commit checked to be the one `vX.Y.Z` tags (LOOM-194) | "Signed by Loomux CI", the commit, version, capabilities, permissions |
| **Third-party** (a directory on the plugin path, or a sidecar) | unsigned, or signed by another identity the host can verify but doesn't know | "Not signed by Loomux" (or "Signed by `<identity>`"), the permissions, and an explicit confirmation: "I trust this plugin with the permissions above" |

**Changed by LOOM-218 (2026-10-23):** a plugin from the plugin directory is no longer installable unsigned
behind a confirmation. Its executable must be vouched for, by a digest the operator pinned
(`LOOMUX_PLUGIN_DIGESTS`, trust `pinned:sha256:<hex>`) or by a Sigstore bundle beside it
(`loomux-plugin-<name>.sigstore.json`: SLSA v1 build provenance over its sha256, signed by a GitHub Actions
workflow the operator lists in `LOOMUX_PLUGIN_SIGNERS`, trust `signed:<workflow>`). It's verified against
`LOOMUX_PLUGIN_TRUSTED_ROOT` or Sigstore's public-good root via TUF, with the LOOM-118 verifier's library.
Otherwise install and upgrade answer `422` with the reason, and an installed one whose executable no longer
verifies is refused at start (its machines keep working). `LOOMUX_PLUGIN_ALLOW_UNSIGNED=true` restores the old
behaviour for local development, logged. Sidecars are unaffected (loomuxd never sees their binary; their image
is the deployment's to pin), as are bundled plugins. First-party release-asset binaries aren't attested yet:
when the release run attests and publishes them, `image.yml`'s identity becomes the signer to list.

Stated plainly in that confirmation, because it is true: a plugin run as a **subprocess runs as loomuxd's
own user**, so it can read loomuxd's database file and process environment; the subprocess boundary isolates
crashes and dependencies, not secrets. The form that limits a third-party plugin is the **sidecar
container**: its own user, its own mounts, only the socket shared. The UI's third-party warning says so and
recommends it, and `GET /plugins/available` marks subprocess third-party plugins `trust: "unsigned"` with
`isolation: "none"`.

A **target-provider plugin is trusted with everything that runs on the machines it makes**: it receives the
machine's host private key to inject (§2.2), so a malicious one could stand up an impostor machine that the
host would connect to and hand agent credentials to. No protocol rule can remove that; it is why install is
explicit, why permissions are shown, and why first-party plugins are the ones bundled.

### 1.7 Data model (migration `00028_plugins`)

```sql
CREATE TABLE plugins (
  id             TEXT PRIMARY KEY,
  name           TEXT NOT NULL,                 -- manifest name ("kubernetes")
  label          TEXT NOT NULL UNIQUE,          -- the instance's name ("cluster-a", "host-a")
  version        TEXT NOT NULL,                 -- installed manifest version
  protocol       TEXT NOT NULL,                 -- "loomux-plugin/1"
  source         TEXT NOT NULL CHECK (source IN ('bundled','dir','socket')),
  path           TEXT NOT NULL,                 -- directory or socket path
  trust          TEXT NOT NULL,                 -- 'bundled' | 'signed:<identity>' | 'unsigned'
  status         TEXT NOT NULL CHECK (status IN ('installing','installed','disabled','error')),
  status_reason  TEXT NOT NULL DEFAULT '',
  enabled        INTEGER NOT NULL DEFAULT 1,
  config         BLOB NOT NULL,                 -- JSON; x-secret fields AES-256-GCM, AAD 'plugin:'||id||':'||field
  capabilities   TEXT NOT NULL DEFAULT '[]',    -- JSON array, as installed (upgrade compares)
  installed_at   TIMESTAMP NOT NULL,
  updated_at     TIMESTAMP NOT NULL
);

CREATE TABLE environments (
  id               TEXT PRIMARY KEY,            -- the short id object names derive from
  target_id        TEXT NOT NULL UNIQUE REFERENCES targets (id) ON DELETE RESTRICT,
  plugin_id        TEXT REFERENCES plugins (id) ON DELETE RESTRICT,   -- NULL after an uninstall with targets=keep
  plugin_name      TEXT NOT NULL,               -- kept for the "created by" badge after an uninstall
  plugin_version   TEXT NOT NULL,
  status           TEXT NOT NULL CHECK (status IN ('creating','starting','running','stopped',
                                                   'recreating','destroying','lost','error','detached')),
  status_reason    TEXT NOT NULL DEFAULT '',
  size             TEXT NOT NULL,
  persistent       INTEGER NOT NULL,
  egress           TEXT NOT NULL,
  image            TEXT NOT NULL,               -- the reference it was created/recreated with
  image_digest     TEXT NOT NULL DEFAULT '',    -- what runs, once known
  host_key         TEXT NOT NULL,               -- the machine's host public key (the pin's source)
  host_private_key BLOB NOT NULL,               -- AES-256-GCM under the master key, AAD 'environment:'||id
  created_at       TIMESTAMP NOT NULL,
  updated_at       TIMESTAMP NOT NULL
);

CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);   -- 'instance_id'
```

The host private key is kept so `start`/`recreate` can give a new pod the same host key, keeping the pin
valid for the machine's whole life; it is encrypted like the managed keys and never in a response. A target
with an `environments` row is a created machine; `targets` itself gains no column. `detached` is the status
after an uninstall with `targets=keep`.

### 1.8 Deployment forms and discovery

| Form | Where the host looks | How it runs | Configuration |
|---|---|---|---|
| **Bundled subprocess** | `LOOMUX_PLUGIN_BUNDLE_DIR` (`/usr/local/lib/loomux/plugins`, set by the image): one directory per plugin with `plugin.json` and the executable | spawned on install/enable with a clean environment (`PATH`, `HOME`, `TMPDIR`, the locale; never `LOOMUX_*`), stdio as the channel, stderr to loomuxd's log prefixed with the plugin label; supervised: restarted with backoff, `error` after three failures in five minutes | from the host at `plugin.configure` |
| **Operator-installed subprocess** | `LOOMUX_PLUGIN_DIR` (default `plugins/` beside the database, on the data volume) | the same | the same |
| **Sidecar / socket** | `LOOMUX_PLUGIN_SOCKET_DIR` (`/run/loomux/plugins`): one `<name>.sock` per plugin, served by a container in the same pod (or a process on the same host) | never spawned; the host connects, `plugin.describe` supplies the manifest; a lost socket is `unavailable` until it is back; one not there yet at start (no file, or nothing listening) is retried with backoff for 10 minutes, shown as `restarting` ("waiting for the sidecar's socket"), then `error` (#465) | from the host at `plugin.configure`, except credentials the container already has mounted (the ServiceAccount token), which its schema marks optional |

All three appear in the catalog with their `source`; the same plugin name from two sources is two catalog
entries, and the sidecar one is preferred by the UI. The protocol and the manifest are identical across
forms: a first-party plugin is one `main` that serves stdio when started with no arguments and a socket when
started with `--listen <path>`.

### 1.9 The target-provider capability: how a machine becomes a target

`providers.Manager` (package `providers/`, host side) is the only code that touches both the registry and a
plugin's `targets.*` methods. Creating a machine:

1. Validate the request (name, plugin instance, size, policy) and refuse if the plugin isn't `installed`
   and enabled, its `check` isn't ok, or its `max_environments` is reached. That count only refuses early: the
   environment row's insert decides, counting and inserting in one statement
   (`Store.CreateEnvironmentWithin`), so two creates at once (two requests, two server or plugin processes)
   can't both take the last place (LOOM-244).
2. Insert the **target row first**, in one transaction with the **environment row**: `kind: remote`,
   `ssh_key_ref` = a key generated for it (origin `target`, as `generate_ssh_key` does), `host`/`user` = the
   address the plugin will give (deterministic, see 2.3; the Kubernetes port is 2222 from the start, the
   Docker plugin's published port is written back when `create` returns, and the target stays not ready until
   then), `ssh_proxy` per the plugin's `targets.describe`, `host_keys` = the generated host public key
   **already pinned**, `workspace_root` = `/data/work`, environment status `creating`. The row exists before
   anything is made, so a crash leaves a `creating` row that startup resumes, never an unowned machine. Like
   every managed target this needs `LOOMUX_MASTER_KEY`: without it `POST /targets` with a `plugin` answers
   `503`, as the managed-mode routes do.
3. In the background (a dispatch-style job on the server's own context, bounded by 10 minutes):
   `targets.create`, then poll `targets.get` until `running`, then the normal target probe. Status moves
   `creating → starting → running`; a failure moves it to `error` with the plugin's reason, and the objects
   are left for inspection (like a failed pane), to be destroyed by `DELETE` or retried by `recreate`.
   A `recreate` of a machine in `error` that the plugin answers `not_found` (it never built it) makes it
   instead, as `start` does, with the recreate's image and size (LOOM-348).
   While the plugin reports the machine's image being pulled (`progress: image_pull` on the environment,
   LOOM-203) the 10 minutes stand still, up to 30 minutes past them: a cold pull of the agent image on a slow
   link (the 542 MB image outlasted both deadlines on TEST) isn't a failure. A pull that fails is `error` with
   the plugin's reason (`ErrImagePull: …`), and a machine stuck any other way, reporting no progress, fails at
   the 10 minutes as before. `progress` is optional: a host that doesn't know it ignores it, and a plugin
   that doesn't send it gets the plain deadline.
4. From then on the target is a managed remote target: the executor, health, agent probes, provisioning and
   the orphan sweep need no change. The `migrate-ssh`, `scan-host-key`, `pin`/unpin and `generate_ssh_key`
   routes answer `409` for a created machine: its connection is the plugin's to manage.

**Idempotency.** Every object a plugin makes is named from the environment id (`lx-<id>` where id is a short
random base32 string, chosen so names fit Kubernetes' 63-character label and DNS rules and Docker's), never
from user text. `create` is get-or-create per object, so a retry after a crash completes what is missing.
Target names are unique already (`409`), so a client retrying `POST /targets` can't make two machines.

**Idle machines (LOOM-217, LOOM-177's gap G4).** With `LOOMUX_MACHINE_IDLE_STOP` set (off by default), the
reconcile then stops a persistent running machine nobody has used for that long: no task on it unfinished, and
the newest of its tasks' last change, its last start and its last hand-over to a dispatch older than the setting
(a host that restarted counts from its own start). The status reason names the idle time; the next dispatch
starts it, as any stopped machine. It frees the pod's CPU and memory and its place in the namespace's `pods`
quota (the PVC stays); an ephemeral machine is left running, its stop being a destroy.

**Reconcile on restart and on every probe.** At startup once each plugin is up, and then on the target probe
interval (`LOOMUX_TARGET_PROBE_INTERVAL`, 5 min), the Manager compares the `environments` table with
`targets.list`:

| Registry says | Plugin says | Action |
|---|---|---|
| `creating` | partial or nothing | resume `create` (idempotent) |
| `running` | running | nothing; the target probe decides readiness |
| `running` | gone (evicted node, deleted by hand) | persistent: `start` again (same address, same data), log it; ephemeral: status `lost`, its workspaces `archived` with a `status_reason`, the user told on the Machines page |
| `stopped` | running | `stop` (the registry is the intent) |
| `destroying` | anything | finish `destroy`, then delete the rows |
| `detached` | anything | nothing: the plugin that made it is gone |
| no row | objects with **this instance's** label | an orphan: logged, and destroyed once older than 24 h (the same TTL as the session orphan sweep) |

Objects without this instance's label are never touched, so a test and a production loomuxd sharing a cluster
can't reap each other's machines. The instance id is generated once and stored in the database (`settings`),
not configured: a restored backup keeps ownership of its machines, and a fresh database on the same cluster
can't claim them. Separate namespaces per instance (§10) are recommended on top.

## 2. From a created machine to a target

### 2.1 Transport: sshd in the machine vs `kubectl exec`

| | sshd in the machine, reached through the existing managed-mode `RemoteExecutor` | a new `TargetExecutor` over the Kubernetes exec API (SPDY/WebSocket) and Docker's exec API, proxied through the plugin |
|---|---|---|
| Code | none new on the executor side; the plugin only injects a key and a host key | a third executor, with its own versions of the LOOM-84/85 work (deadlines, slots, failure classes, `RunOnce` stdin scripts, paste-buffer round trips), and a streaming protocol between host and plugin |
| RBAC | `pods/exec` **not** needed: the most powerful namespaced verb stays ungranted | `pods/exec` on every agent pod: whoever holds the token can run anything in them |
| Load and latency | one multiplexed SSH connection per target, as today | every `send-keys`/`capture-pane` is an API-server exec session, audited and throttled by the API server, relayed through the plugin |
| Two plugins | identical path for Kubernetes and Docker, and for any later VM or VPS plugin (they all have sshd) | two exec APIs to implement and keep in step; a VM plugin would need ssh anyway |
| Human attach | `kubectl exec -it … tmux attach`, `docker exec`, or ssh via a port-forward; attach-info names them | the same |
| Cost | sshd (OpenSSH) in the agent image, ~10 MB; a port the NetworkPolicy must allow from loomuxd only | nothing in the image; a streaming protocol in the plugin system |

**Recommendation: sshd in the machine.** It makes a created machine a normal managed target, which is the
whole point: the executor hardening, health, the sweeper and `test` all apply unchanged; every plugin, VM and
VPS ones included, shares one connection story; and the plugin protocol stays request/response. The exec API
is kept out of v1 entirely, so the ServiceAccount never needs `pods/exec`. The plugin model doesn't change
this: a plugin that can't offer sshd (none planned) would need a new executor capability, not a new transport
for these two.

### 2.2 Bootstrap: the key goes in, the host key comes from the host

Two things make the first connection work without a scan, a TOFU step or a person:

- **authorized_keys**: the target's managed public key (generated as for any target, origin `target`, one key
  per machine) is passed in `spec.ssh.authorized_key`, prefixed with
  `no-port-forwarding,no-agent-forwarding,no-X11-forwarding` (not `no-pty`: tmux needs one). No `from=`
  restriction: loomuxd's pod IP isn't stable, and the NetworkPolicy (§4) is what limits who reaches port 2222.
- **The host key is generated by the host**, not by sshd on first boot: ed25519, private half passed in
  `spec.ssh.host_private_key` for the plugin to place in the machine, public half **pinned on the target row
  before the machine exists**. So managed mode's "no pin, no connection" rule is satisfied from the start,
  there is no window in which a different machine could answer, and `start`/`recreate` reuse the same host key
  so the pin never changes. `scan-host-key`/`pin` answer `409` for a created machine, with the reason.

How the two files reach the machine is plugin-specific (§8, §9); in both the image's entrypoint copies them
into a private 0700 directory with 0600 modes before starting sshd, the same pattern as `deploy/entrypoint.sh`
uses for `~/.ssh` (a Secret volume is root-owned 0644, and sshd's `StrictModes` wants the key private).

```jsonc
// targets.create params (the host builds it; the plugin never sees anything else)
{"id": "k7f3q2", "target_id": "…", "name": "builds", "size": "medium", "persistent": true, "egress": "internet",
 "image": "ghcr.io/loomux/agent@sha256:…",
 "ssh": {"authorized_key": "no-port-forwarding,… ssh-ed25519 AAAA… loomux-builds", "host_private_key": "-----BEGIN OPENSSH PRIVATE KEY-----…",
         "host_public_key": "ssh-ed25519 AAAA…", "port": 2222},
 "labels": {"loomux.io/instance": "…", "loomux.io/target": "…", "loomux.io/environment": "k7f3q2"}}
```

### 2.3 Addressing

- **Kubernetes**: the pod sets `hostname: lx-<id>` and `subdomain: <subdomain>`; one headless Service named
  `<subdomain>` (created once by the manifests, selector `loomux.io/role=agent`) makes
  `lx-<id>.<subdomain>.<namespace>.svc.cluster.local` resolve to the pod's current IP. The target's `host` is
  that name (it passes the managed-mode host grammar), `ssh_port` 2222, `ssh_proxy: none` (in-cluster; the
  Tailscale sidecar isn't in the path). A restarted pod gets a new IP and the same name, and the same host key,
  so nothing on the target row changes. The host knows the name before `create` because the plugin's
  `targets.describe` reports its `address_template`.
- **Docker**: the container publishes 2222 on the docker host's configured `bind_address` (its tailnet IP) at a
  host port the plugin probes once from Docker's ephemeral range and then fixes for the machine's life (§9),
  returned by `create`; the target's `host` is the docker host's address from the plugin's configuration,
  `ssh_port` that port, `ssh_proxy` what the plugin's configuration says (`default` through the sidecar from
  the cluster). When loomuxd runs as a bare binary on the docker host itself, `bind_address` may be
  `127.0.0.1`.

### 2.4 Workspaces: one machine per target, one volume per machine

**A machine is a target, not a workspace.** The registry's model (a workspace is a directory on a target;
the router picks a target when it provisions) stays as it is, and a machine made for "project X" simply gets
its first workspace provisioned there the usual way. A per-workspace machine (pod per workspace, with the
target 1:1 to it) is a later mode if wanted, not v1: it would need the router to create machines and a
different cost model (one PVC per repository).

Each machine has one volume mounted at `/data`:

| Path | Role | Why one volume |
|---|---|---|
| `/data/work` | the target's `workspace_root`; workspaces are directories under it, confined as today | one PVC per machine keeps Ceph's object count and the quota simple |
| `/data/home` | `$HOME` of the agent user: `~/.cache/loomux/completion-markers`, `~/.claude` (`CLAUDE_CONFIG_DIR=/data/home/.claude` so `.claude.json`, which holds the account and the folder trust, lands in the volume too), `~/.codex`, git config | a one-time interactive sign-in and the folder trust survive restarts and image updates |

`persistent: true` (default) backs `/data` with a PVC (Kubernetes) or a named volume (Docker), sized by the
chosen size's `disk`; `stop` frees the pod/container and keeps it; `recreate` (a new image, another size)
keeps it; `destroy` deletes it. `persistent: false` backs `/data` with an `emptyDir` / anonymous volume: cheap
scratch for throwaway work, gone with the machine; `stop` isn't offered for it (it would be a destroy), and a
lost ephemeral machine archives its workspaces with the reason. In both cases `/` is read-only, `/tmp` is a
tmpfs (tmux's socket and the paste buffers live there), and the health probe's disk-free number is `/data`'s.

The existing workspace rules hold unchanged: `DELETE /workspaces/{id}` never touches files; a `failed`
workspace is kept for inspection; the 1 GiB free rule applies to `/data`.

## 3. The agent image (`ghcr.io/loomux/agent`)

Built from this repo (`deploy/agent/Dockerfile`, `deploy/agent/entrypoint.sh`, `deploy/agent/sshd_config`) by
`agent.yml` as the first step of the release run (LOOM-194, `docs/release/versioning.md`, "Images"), on the
server's version line but sparsely: rebuilt only when `deploy/agent` changed since the current image's
commit, and then tagged `<version>`, `sha-<short>` and `main`; otherwise the current image is reused. Either
way the plugins built in that run pin it as `tag@digest`: a plugin's configuration names the image
(`agent_image`, defaulting to the one the plugin was built with), exactly as the manifests pin the server
image.

**Contents.** Debian slim (glibc: the agent CLIs ship native binaries), Node.js 22 LTS (Claude Code requires 22
or later; Codex is an npm package too), `@anthropic-ai/claude-code@<pinned>`, `@openai/codex@<pinned>`,
`@opencode/cli@<pinned>` (opencode 2; each pinned to an exact version, above the floors in `agents/README.md`, with
`DISABLE_AUTOUPDATER=1` so a container never drifts from what was tested), `tmux`, `openssh-server`, `git`,
`python3` (the Claude Code folder-trust script), `ripgrep`, `curl`, `ca-certificates`, `tzdata`, `jq`, and a
minimal build toolchain only if a size budget allows it (open question 10). No Docker CLI, no kubectl, no
cloud CLIs: an agent that needs one asks for it in chat and the install offer runs in its pane like on any
target.

**User.** `agent`, uid/gid 10002, `$HOME=/data/home`. Distinct from the server's 10001 so a misconfigured
volume can never be read across. The image also sets `CLAUDE_CONFIG_DIR=/data/home/.claude`.

**sshd.** Runs as `agent` (not root: no privilege separation user, no setuid), `Port 2222`,
`HostKey /run/loomux/ssh/host_ed25519` (copied in by the entrypoint from wherever the plugin put it, 0600),
`AuthorizedKeysFile /run/loomux/ssh/authorized_keys` (likewise), `PasswordAuthentication no`,
`KbdInteractiveAuthentication no`, `PubkeyAuthentication yes`, `AllowUsers agent`, `AllowTcpForwarding no`,
`AllowAgentForwarding no`, `X11Forwarding no`, `PermitUserEnvironment no`, `UseDNS no`, `LogLevel VERBOSE`
to stderr (the pod log is the only place a failed login is visible). The entrypoint ends with `exec sshd -D -e
-f /etc/loomux/sshd_config` so the container's process 1 is sshd and its exit is the pod's.

**Agent auth gets in two ways, never a third.**

1. **Vault credentials at launch**, as on every target: `credentials.ShellEnvPrefix` puts the resolved
   values in the pane's environment. For a machine Loomux made this is the natural path, so the vault gains a
   **target scope**: `POST /credentials` accepts `target_id` (optional, like `workspace_id`/`agent_type`),
   and the precedence becomes workspace+agent > workspace > target+agent > target > agent > global. The user
   stores `ANTHROPIC_API_KEY` or a `CLAUDE_CODE_OAUTH_TOKEN` (from `claude setup-token`, a one-year token for
   subscription plans), `OPENAI_API_KEY`, a `GITHUB_TOKEN`, scoped to the machine, and every agent launched
   there has them. Checked 2026-10-08 against code.claude.com: `ANTHROPIC_API_KEY` is used in interactive
   mode after a one-time in-pane confirmation, `CLAUDE_CODE_OAUTH_TOKEN` takes precedence over stored
   credentials; the exact env names for Codex and opencode are confirmed in LOOM-179's image smoke test, not
   assumed here.
2. **A one-time interactive sign-in** kept in `/data/home`: attach (`kubectl exec`), run `claude` or
   `codex login`, finish the browser flow with the paste-code fallback. The `login_required` error class
   (LOOM-97) already leaves the pane for exactly this. With `CLAUDE_CONFIG_DIR` in the volume the sign-in
   survives restarts and image updates.

What never gets in: any `LOOMUX_*` variable, the master key, the managed private keys, a ServiceAccount
token, the docker socket, the plugin's own credentials. The pod's environment is only what the image sets;
the pane's environment is the image's plus the vault values for that workspace, agent and target.

**Updates.** The environment records the image reference and digest it runs. A machine whose digest differs
from its plugin's configured image shows `update_available: true`, and `POST /targets/{id}/recreate` replaces
it with the configured image, keeping `/data` and the address. It is refused (`409`) while a task is mid-turn
or taken over. There is no in-place `npm update`: a version change is an image change, reviewed as a server
PR bumping the pin, like a web bump.

## 4. Security and threat model

The single-user assumption of v1 holds: everything a plugin makes belongs to the one user, and the routes
below join the "admin-only once there are roles" list the freeze review keeps (section D).

| Asset / threat | Mitigation |
|---|---|
| **Infrastructure credentials** (the ServiceAccount token = make/delete pods in one namespace; the docker host's SSH = root-equivalent on that host, since the docker group is) | they belong to the plugin, not the host: stored encrypted in the plugin's config and handed over on the private channel (subprocess form), or **mounted into the plugin's container only** (sidecar form, the recommended one on Kubernetes), where loomuxd's container has no token at all. Kubernetes: a dedicated ServiceAccount for the plugin bound to a **Role in the agents namespace only** (pods, PVCs, Secrets: create/get/list/watch/delete; `pods/log` get; Events list; **no `pods/exec`, no `services`, nothing cluster-wide, nothing in the `loomux` namespace**). Docker: the plugin's own SSH key to the docker host, pinned host key, no docker TLS client certs |
| **A compromised loomuxd** (its HTTP surface, a token) | can only do what the protocol offers: make and destroy labelled machines within the plugin's quota, never arbitrary API calls, in the sidecar form. In the subprocess form the token is in the same container: no boundary, stated in §1.6 |
| **A malicious or buggy plugin** | runs out of process; its output is validated (addresses by grammar, statuses by list, strings bounded); it never receives the vault, the managed private keys or another machine's material; a third-party one must be explicitly trusted with its declared permissions. It **is** trusted with everything on the machines it makes (§1.6): first-party plugins are therefore the bundled ones |
| **The docker socket inside an agent container** | never mounted; the plugin talks to the engine from its own process, and the agent image has no docker client. Agent containers get `--cap-drop ALL`, `--security-opt no-new-privileges`, a non-root user, `--read-only`, `--pids-limit` |
| **An agent reaching loomuxd** (its API, its database PVC, its SOCKS sidecar) or the cluster | agents live in **another namespace** (`loomux-agents`) with a default-deny ingress NetworkPolicy (only loomuxd's pod may reach 2222) and an egress policy that allows kube-dns and the internet but **denies the cluster CIDRs, RFC 1918, the Tailscale CGNAT range, link-local and loopback** (`ipBlock` with `except`), so a pod can't reach the API server, loomuxd, Ceph, the LAN or the tailnet. Egress `none` cuts the internet too. **This depends on a policy engine** (next row) |
| **A trusted machine** (egress `trusted`, LOOM-226) reaching the LAN, the nodes and the tailnet | by design, for the machines an admin names: off unless the cluster has policy (e) (§10 item 6) **and** the plugin's `trusted_machines` lists the target's name **and** the create asks for it; never a default; logged by the host and the plugin; withdrawn by taking the name out (the machine turns `error`, can't start) or, at once, by deleting (e). Still no ServiceAccount token, no other pods or Services, no metadata address. Its agent can do on the LAN what the LAN lets anyone do, so a trusted machine should run only what you would run on a LAN host |
| **NetworkPolicy not enforced** (the cluster today: Talos-default Flannel v0.27.4 with no policy controller; a deny-all policy was proven to block nothing) | the Kubernetes plugin's `check` **tests enforcement** (§8): it runs a short canary pod labelled `egress=none` that tries to reach the API server's ClusterIP and an external address and exits with the result, read from the pod's status (no exec). Not enforced ⇒ a warning on the plugin and on every machine it makes ("Network isolation is not enforced on this cluster: agents can reach cluster services, the LAN and the tailnet"), the `egress` choice is withdrawn from `targets.describe` (so the UI can't offer `none` and the user can't believe a machine is confined), and the plugin's setting `require_network_policy` (default `false`) decides whether machines may be created at all; **set it to `true` for production** (§10). An engine (the cluster's first choice is kube-network-policies, a policy-only nftables DaemonSet) makes the warning go away on the next `check` |
| **An agent reaching another agent's machine** | default-deny ingress between pods in the namespace; `enable_icc=false` on Docker |
| **An agent escaping the container** | Pod Security Admission `restricted` on the namespace: `runAsNonRoot`, seccomp `RuntimeDefault`, all capabilities dropped, no privilege escalation, read-only root, no host namespaces or host paths; the plugin's pod spec is written to pass `restricted` and CI asserts it. A sandboxed runtime (gVisor/Kata `RuntimeClass`) isn't in the cluster today and is left as a later plugin setting (open question 14) |
| **Resource exhaustion** (a runaway build, a fork bomb, a full disk) | requests and limits from the chosen size, `pids` limit, PVC size; a `ResourceQuota` and `LimitRange` on the namespace cap the total; `max_environments` per plugin instance caps the count, enforced by the host's atomic admission of the environment row (§1.9; each plugin also counts, per process, which also catches the machines the host has no row for); the 1 GiB free rule keeps provisioning off a full volume |
| **Secret exposure** | the managed private key stays in the host (in-process agent, LOOM-138); the machine's host private key is stored encrypted in the registry and placed in the machine via a Secret only the plugin's Role can read, mounted into only that pod; the `authorized_keys` line is public material. Plugin secrets are write-only through the API, and **text a plugin produces is scrubbed of the plugin's own configured secret values** before it is stored, shown or logged: its stderr lines, RPC error messages and check problems reach `status_reason`, `instance_reason`, `check.problems` and the log only after that pass (the LOOM-156/157 redaction, applied with the plugin's secrets). Vault values reach the pane's environment at launch, as on every target, and are visible to that agent by design, never written to the volume by Loomux. Pod names, labels and annotations carry ids and the target name, never hosts, users or key material |
| **A compromised agent image** (supply chain of three npm packages) | exact version pins, `DISABLE_AUTOUPDATER`, the image rebuilt only by a reviewed PR, pinned by digest in the plugin's configuration, scanned in CI (`trivy`, fail on critical) |
| **A compromised plugin artifact** | first-party plugins verified by attestation at install when not bundled; bundled ones share the image's supply chain; third-party ones need explicit trust |
| **Name/argument injection** (user text into object names, ssh argv, the protocol) | object names derive from random ids only; the target's host is the deterministic DNS name and passes the managed-mode grammar; the user's name is a label value, validated against Kubernetes' label grammar or dropped to an annotation; plugin config values pass the schema before they reach the plugin |
| **Who may install plugins, create, stop, destroy machines** | every route is behind `requireAuth`; with roles these are admin routes |
| **Lost master key** | plugin configs and host keys become unreadable: plugins show `error` and must be reconfigured; created machines fail like any managed target and are recreated. Documented in backup-restore |
| **A second Loomux instance on the same cluster** | instance id label on every object and `targets.list` filtered by it (the plugin receives the id at `configure`); separate namespaces recommended |

**Multi-tenant assumptions.** One user, one namespace, one quota. Nothing in this design assumes otherwise,
and nothing prevents a later per-user namespace: the Manager keys everything by instance id, a user id would
be one more label and one more plugin configuration parameter.

## 5. API additions (additive to v1)

All additions; nothing existing changes shape or meaning. Each is recorded in the contract golden file with
`-update` in its PR.

**Plugins** (§1.5)

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/plugins/available` | the catalog: `{plugins: [{name, title, version, protocol, vendor, source, path, trust, isolation, capabilities, permissions, config_schema, installed: [ids]}]}` |
| `GET /api/v1/plugins` | installed instances: `{plugins: [{id, name, label, version, available_version, protocol, source, trust, status, status_reason, enabled, capabilities, config (secrets as {set: bool}), check: {ok, problems: [{code, message, severity}]}, machines: n, installed_at, updated_at}]}` |
| `POST /api/v1/plugins` `{plugin, source?, label, config}` | install; `201` with the instance; `400` (schema), `409` (label), `503` (no master key), `422` with the `check` problems when it starts but can't work |
| `GET /api/v1/plugins/{id}` | one instance, as in the list |
| `GET /api/v1/plugins/{id}/targets` | what it offers for a new machine, its `targets.describe` now: `{sizes, persistent_default, egress_options, image, max_environments, environments}` (LOOM-238); `409` when it isn't running or makes no machines |
| `PUT /api/v1/plugins/{id}/config` | reconfigure; secrets omitted keep their value, `""` clears |
| `POST /api/v1/plugins/{id}/enable`, `.../disable`, `.../upgrade`, `.../check` | lifecycle; `check` re-runs the plugin's self-test and returns its problems |
| `DELETE /api/v1/plugins/{id}?targets=destroy\|keep` | uninstall; `409` with the targets when it has any and the parameter is absent |

**Targets**

- `POST /api/v1/targets` accepts a new optional object `plugin: {id, size, persistent, egress}`. With it,
  `kind` must be `remote` or omitted, and `host`, `user`, `ssh_port`, `ssh_key_id`, `generate_ssh_key`,
  `ssh_proxy`, `workspace_root` must be absent (`400` naming the field): the plugin sets them. The policy
  fields work as before. Answer: `201` with the target, `plugin.status: creating`; creation continues in the
  background. `422` when the plugin's `check` isn't ok (the problems in the body), including
  `require_network_policy` refusing.
- Target responses gain `plugin` (null for a registered host):
  `{id, name, label, version, environment_id, status, status_reason, progress, size, persistent, egress, image,
  image_digest, update_available, warnings: [{code, message}], created_at}`. `progress` is `image_pull` while
  a machine coming up pulls its image and empty otherwise (LOOM-239), so a client needn't read it from
  `status_reason`. `warnings` carries the plugin's
  machine-level warnings (network isolation not enforced). `ready`/`next_step` keep their meaning; `next_step`
  stays null while the machine is coming up, and `plugin.status` says why the target isn't ready.
- `GET /api/v1/targets/{id}` (new; listed as addable in the freeze review), so the web can poll one target
  while it is created.
- `PUT /api/v1/targets/{id}` on a created machine refuses (`400`) the connection fields it refuses on create;
  name, `permission_mode`, policy and `relay` stay editable.
- `POST /api/v1/targets/{id}/stop`, `POST /api/v1/targets/{id}/start`,
  `POST /api/v1/targets/{id}/recreate` (body `{size?}`; the image is always the plugin's configured one):
  `202` with the target; `409` while a task there is mid-turn or taken over, `409` for `stop` of an ephemeral
  machine or when the plugin lacks the capability, `409` when the plugin is disabled or detached,
  `404`/`409` for a registered host.
- `DELETE /api/v1/targets/{id}` on a created machine **cascades**: refused (`409`, listing what blocks) while
  any task is mid-turn or taken over; otherwise it deletes the target's workspaces with their tasks (as
  `DELETE /workspaces/{id}` does, one transaction), its target-scoped credentials, destroys the machine (data
  included) through the plugin, deletes the generated key and the rows. A `detached` machine (its plugin
  uninstalled with `targets=keep`) is deleted the same way minus the destroy, with the response saying the
  machine itself must be removed by hand. For a registered host the existing rule (refuse while workspaces
  exist) is unchanged.
- `scan-host-key`, `pin`, `DELETE .../pin`, `migrate-ssh` answer `409` on a created machine.

**Credentials**: `POST /api/v1/credentials` accepts `target_id`; `GET` lists it; the uniqueness rule becomes one
name per (workspace, target, agent_type) scope.

**Attach-info**: gains `attach_commands: [{via, command, argv?}]` beside the unchanged `attach_command`, from the
plugin's `targets.attach_commands`: for a Kubernetes machine `via: "kubectl"`, `kubectl -n <ns> exec -it
<pod> -- tmux -L <socket> attach -t <session>` (the pod's DNS name isn't resolvable from a laptop; this is);
for Docker `via: "docker"`, `ssh <host> docker exec -it <container> tmux -L <socket> attach -t <session>`;
`<socket>` is the instance's (`LOOMUX_TMUX_SOCKET`, default `loomux`), which the host passes in, since the
image starts no tmux itself and the host runs every session over ssh on that socket (LOOM-210);
`via: "ssh"` with the plain form for every target. The host validates the returned commands against a
grammar (no newlines or control characters, bounded) and shows them as text; it never runs them.
A takeover with `mode: "watch"` answers with the read-only forms of the same commands instead (LOOM-272, §1.3
"Read-only attach"): `tmux -L <socket> attach -r -t <session>` locally, over ssh and inside the plugin's exec.
Each command also carries `argv` (LOOM-269): the same command as the arguments a client executes directly,
with no shell, so nothing has to be split or quoted. The plugin returns it beside `command`; the host bounds
it (at most 64 arguments and 2048 bytes, a program named, no NUL or line break) and drops an `argv` that
fails, offering the command without one, as it does for a plugin that sends none. The ssh form's `argv` is
`ssh [-p <port>] <user>@<host> -t "<remote command>"`, the remote command one argument.

**Health and metrics**: `GET /health/deep` gains a `plugins` component (each instance's `check`);
`loomux_plugins{plugin,status}`, `loomux_environments{plugin,status}` and
`loomux_plugin_calls_total{plugin,method,outcome}` are exported. Lifecycle steps are logged as structured
records (`plugin start`, `environment create`, with ids and the plugin's message, never key material or
config secrets).

## 6. Web UX (loomux/web, separate PR)

**Plugins page** (Settings → Plugins): a catalog of available plugins as cards (title, vendor, version,
source, a trust line: "Part of this Loomux release" / "Signed by Loomux CI" / "Not signed by Loomux"), each
with **Install**. The install dialog shows the manifest's permissions as a list the user must scroll
through, the capabilities in plain words ("creates machines; can stop and start them; can keep their data"),
a form generated from `config_schema` (secrets as password fields with "set" state, `ssh-private-key` fields
with a **Generate** button that shows the public half to copy into `authorized_keys`), a **label** field, and
for a third-party plugin the explicit trust checkbox naming the isolation it has. Installing runs the check
and shows its problems inline (with the `network_policy_not_enforced` warning rendered as a yellow banner,
not an error). Installed instances show status, `check` problems, **Configure**, **Disable**/**Enable**,
**Upgrade** (when `available_version` differs, with both versions), **Uninstall** (a dialog listing its
machines with the two choices: destroy them, or keep them as plain hosts).

**Machines page** (the Targets page, renamed in the web; the API keeps `targets`): registered hosts and
created machines in one list, with filter chips **All / Registered / Created**. **Add machine** opens a
two-way choice:

- **Register a host** — the LOOM-138 wizard (host, user, verify host key, authorize, test), unchanged.
- **Create a machine** — shown only when an installed, enabled plugin passes its check. Fields: plugin
  instance (hidden when there is one), name, size (cards with cpu/memory/disk), **Keep data** toggle
  (persistent, on by default, shown only with `targets.persistent`+`targets.ephemeral`), egress (Internet /
  None, shown only when the plugin offers it; absent with a one-line reason when network isolation isn't
  enforced), and the usual policy block collapsed. **Create** posts and the new card appears at once with a
  progress strip driven by `GET /targets/{id}`: Creating → Starting → Ready, or an error with the plugin's
  reason and a **Retry** (recreate) button.

A created machine's card carries a badge **Created by Kubernetes · cluster-a** (`plugin.label`), `medium ·
keeps data`, the usual health line, its warnings, and actions **Stop**/**Start** (with `targets.stop_start`),
**Update** (only when `update_available`, with the configured image named), **Delete** (a confirmation
listing the workspaces and saying the data goes with it; for a detached machine, that the machine itself must
be removed by hand). The attach panel shows the `kubectl`/`docker` command from attach-info first, the ssh
form second. A stopped machine's workspaces are shown greyed with "machine stopped"; a dispatch to one starts
it first (§7). A machine whose plugin is disabled or removed says so on the card and loses the lifecycle
buttons.

## 7. The router's view of plugins

The routing model sees a created machine as it sees any target: id, name, kind `remote`, agents, problem,
policy (`TargetSnapshot`), plus two new fields: `CreatedBy` (the plugin name, or empty) and `Ephemeral`.
The prompt says what they mean: "a machine Loomux created; only its own workspaces are there; an ephemeral
one loses its files when it is destroyed". Policy defaults for created machines are the permissive ones
(purpose personal, provision and shell allowed, no confirmation), since nothing else runs there, and the user
can tighten them in the form. The model never sees plugin names beyond that and the machine plugins' offers
(below), nor any configuration.

**Dispatch to a stopped machine.** A `use_workspace`/`provision_workspace`/`run_command` aimed at a target
whose machine is `stopped` starts it first (a dispatch stage, bounded like a provisioning run, shown in the
audit trail as an event) and then goes on; `creating`/`starting` waits for readiness up to the same bound
(5 minutes), which stands still while the job following the machine sees its image pulling (`progress:
image_pull`), up to 30 minutes more, as the job's own deadline does (LOOM-222);
`error`/`lost`/`detached`-and-unreachable fails the dispatch with `target_unhealthy` and the reason. The
snapshot's `Problem` says "stopped; will be started" so the model doesn't avoid the target.

**Creating a machine from chat (`provision_target`, LOOM-216).** The routing model may *propose* a machine,
never create one:

- **What the model sees.** While a plugin instance is installed, enabled, running and declares
  `targets.create`, each routing call lists it as a machine plugin: its id, plugin name and label, its sizes
  (name, CPU, memory, disk), which kinds of machine it makes and its default, its egress options, and its
  machine count and limit, all from its `targets.describe` (bounded as for `GET /plugins/{id}/targets`,
  reused for 30 s; a describe slower than 3 s leaves that plugin out, and a refresh in flight holds up only the
  message that started it, the others using the last offers). Never its configuration. The `new_target` fields (`plugin_id`, `name`, `size`,
  `keep_data`, `egress`) are bound to those lists in the schema and checked per plugin in Go. With no such
  plugin, `provision_target` isn't offered and a request for a machine gets a direct answer naming how to get
  one (install a plugin, or `POST /targets`); the router gives that answer itself if a model proposes one anyway.
- **The offer.** Nothing is made on the decision. The name must be a workspace-style slug that no target
  has. The request is resolved as `POST /targets` would resolve it (`providers.Manager.Plan`: the plugin's
  default size, persistence and non-trusted egress filled in, its quota checked), and shown in full: name,
  plugin, size with any requests (LOOM-241), whether data is kept, the network, and how many machines the
  plugin has. It waits for the conversation's next message under the same rules as the other offers (a fixed
  list of whole-message confirmations, one-shot, 15 minutes, in memory, a web card of kind `create_target`).
- **Egress `trusted`.** Never a default. The router plans it only with `NamedTrust`: the host asks the plugin's
  `targets.describe` for that machine's name and goes on only when the answer is for that name (`for_name`)
  and lists `trusted`, which the Kubernetes plugin does only for a name `trusted_machines` lists. Any other
  name is refused before an offer is made, and a plugin older than LOOM-216, which can't answer for a name,
  is a no. A plan whose egress came back `trusted` without being asked for is refused too. The API's create
  is unchanged: there the plugin's own create refuses an unlisted name.
- **The yes.** The request is planned again and created only if it would make the same machine that was shown
  (the plugin's counts aside); otherwise nothing is created and the user is told to ask again. A yes refused
  there (the offer changed, the name was taken meanwhile, the quota was reached, the plugin went away, the
  create failed) leaves the card `denied` with the reason in `status_reason`, never `approved`. The target gets
  a created machine's permissive default policy (above), as from the API, and comes up in the background. The
  reply says so; the turn doesn't carry the original request on, since a machine takes minutes to come up.

## 8. The Kubernetes plugin (LOOM-179)

**Packaging.** Its own Go module, `plugins/kubernetes` (so its dependencies never enter the server's
`go.mod`), with `plugins/kubernetes/cmd/loomux-plugin-kubernetes` inside the module (a `cmd/` at the root
would pull client-go into the server's module). The module replaces `github.com/Loomux/server` with `../..`;
no `go.work` is committed, so the root's `go build ./...`, `go vet` and `govulncheck` stay in module mode and
the server image's build is unchanged (`go work init . ./plugins/kubernetes` is a local convenience). Built three ways by `plugins.yml`: a binary bundled in the
server image at `/usr/local/lib/loomux/plugins/kubernetes/` (with `plugin.json`), a signed release asset,
and the image `ghcr.io/loomux/plugin-kubernetes` (distroless static: a pure-Go plugin execs nothing). Started
with no arguments it serves stdio; with `--listen /run/loomux/plugins/kubernetes.sock` it serves the socket
(the sidecar form). Its stderr is its log.

**Client.** `k8s.io/client-go`, in-cluster (the mounted ServiceAccount: sidecar form) or from the
`kubeconfig` secret in its configuration (a subprocess outside the cluster, tests). Revision 1 preferred a
hand-written REST client to keep the server's dependency graph small; with the plugin as its own module that
reason is gone, and client-go's in-cluster and kubeconfig handling, typed objects and watch are worth having
(open question 18).

**Configuration** is the schema in §1.4 plus `require_network_policy` (boolean, default `false`; see
below) and, later, `runtime_class`. `targets.describe` reports the sizes, the image, the address template
`lx-{id}.<subdomain>.<namespace>.svc.cluster.local:2222`, `ssh_proxy: none`, and the egress options, which it
withdraws when network isolation isn't enforced.

**Objects per machine**, all labelled `app.kubernetes.io/managed-by=loomux-plugin-kubernetes`,
`loomux.io/instance=<instance id>`, `loomux.io/target=<target id>`, `loomux.io/environment=<env id>`,
`loomux.io/role=agent`, `loomux.io/egress=internet|none|trusted` (what the NetworkPolicies select on), and annotated
`loomux.io/target-name=<name>`:

| Object | Name | Notes |
|---|---|---|
| Secret | `lx-<id>-ssh` | `host_ed25519` (private), `authorized_keys`; `type: Opaque`; mounted read-only at `/etc/loomux/ssh-src`, copied by the entrypoint |
| PersistentVolumeClaim | `lx-<id>-data` | `ReadWriteOnce`, the configured `storage_class`, the size's `disk`; only for `persistent: true` |
| Pod | `lx-<id>` | below |

**The pod spec** (what CI asserts, field by field):

```yaml
metadata: {name: lx-<id>, labels: {...}, annotations: {loomux.io/target-name: <name>}}
spec:
  hostname: lx-<id>
  subdomain: <subdomain>                       # with the headless Service: a stable DNS name
  automountServiceAccountToken: false
  enableServiceLinks: false                    # no *_SERVICE_HOST env telling the agent about the cluster
  restartPolicy: Always                        # sshd exits → kubelet restarts it; data stays
  securityContext: {runAsNonRoot: true, runAsUser: 10002, runAsGroup: 10002, fsGroup: 10002,
                    seccompProfile: {type: RuntimeDefault}}
  containers:
  - name: agent
    image: <agent_image>                       # by digest once known
    env: [{name: HOME, value: /data/home}, {name: CLAUDE_CONFIG_DIR, value: /data/home/.claude}, {name: TZ, value: <host's>}]
    ports: [{name: ssh, containerPort: 2222}]
    resources: {requests: {cpu: <size's cpu_request, else cpu>, memory: <size's memory_request, else memory>},
                limits: {cpu: <size>, memory: <size>, ephemeral-storage: 2Gi}}   # LOOM-241
    securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
    readinessProbe: {tcpSocket: {port: ssh}, periodSeconds: 5}
    volumeMounts:
    - {name: data, mountPath: /data}
    - {name: tmp, mountPath: /tmp}
    - {name: run, mountPath: /run/loomux}
    - {name: ssh-src, mountPath: /etc/loomux/ssh-src, readOnly: true}
  volumes:
  - name: data; persistentVolumeClaim: {claimName: lx-<id>-data}   # or emptyDir: {sizeLimit: <disk>} when ephemeral
  - {name: tmp, emptyDir: {sizeLimit: 1Gi}}
  - {name: run, emptyDir: {medium: Memory, sizeLimit: 1Mi}}
  - {name: ssh-src, secret: {secretName: lx-<id>-ssh, defaultMode: 0400}}
```

This passes Pod Security `restricted`. There is no init container and no `pods/exec`: the entrypoint does the
copy, and the plugin learns the pod is up from `status.phase`/`containerStatuses`, the host from the target
probe over SSH.

**Lifecycle mapping.** `create` = Secret, PVC, Pod (get-or-create each). `stop` = delete the Pod (Secret and
PVC stay). `start` = create the Pod again. `recreate` = delete the Pod, create it with the new image/size.
`destroy` = delete Pod, PVC, Secret (each tolerating 404). `health` = phase, container state, restart count,
the last Event message on failure (`ImagePullBackOff`, `Pending` on a PVC that can't bind, an evicted pod),
reported in `status_reason` in the plugin's words. Bare Pods rather than a StatefulSet/Deployment: the host
reconciles on every probe already, there are no `apps` RBAC verbs to grant, and a one-replica StatefulSet
would still need the same volume and address handling (open question 9).

**The network-isolation check.** NetworkPolicy is only as real as the cluster's policy engine, and
the cluster has none today (Talos-default Flannel, no policy controller: a deny-all policy was proven to
block nothing). So `plugin.check` **tests enforcement rather than assuming it**: it creates a short-lived
canary pod `lx-netcheck-<rand>` from the agent image, labelled `loomux.io/role=agent` and
`loomux.io/egress=none` (which the §10 policies confine to kube-dns only), restricted-compliant like every
other pod, which tries, all at once, the API server (`<API server address>:443` and
`kubernetes.default.svc.cluster.local:443`: exit 10), kube-dns on its metrics port 9153 (exit 14: in-cluster,
so no outside firewall can stand in for the engine), the link-local metadata address `169.254.169.254:80`
(exit 13) and the internet (`1.1.1.1:443`, `github.com:443`: exit 11), else exits 0; the plugin reads the
exit code from the pod's status and deletes it. A target that answers is tried again, up to
15 times a second apart, and decides only if it still answers: a policy engine confines a new pod only once
it has learned its address, and kube-network-policies on the cluster left new pods unconfined for about
2 s (measured 2026-10-13), which made a single try read an enforcing cluster as not enforced. Exit 0 means all were blocked (enforced);
10, 14, 13 or 11 means a `none` pod could reach the cluster, the metadata address or the internet (not enforced). It
runs at install, after a configuration change, on `POST /plugins/{id}/check`, and once every six hours.

**The policies, too (LOOM-201).** The canary samples a few destinations and can't show that no other one
answers: NetworkPolicies are additive, and one more that lets agents reach `169.254.169.254` or a LAN service
passed the canary while every `none` machine could reach it. So `none` also rests on the policies, which the
plugin lists (`networkpolicies list`) on every check, describe and create. Every policy in the namespace that
may select a `none` machine (by its role, egress or instance label, or by anything one machine's target or
environment label could match) must allow it §10's (c) and nothing else: pods `k8s-app=kube-dns` in
`kube-system`, UDP or TCP 53. And one that selects every `none` machine must isolate it for egress (§10's (a),
or (c) itself). Otherwise check reports `network_policy_allows_egress`, naming the policy (warning; error with
`require_network_policy`), and `none` is withdrawn. The canary's "enforced" serves describe and create for 10
minutes. Describe never waits for a canary; past 5 minutes it starts one in the background, so a cluster in use
renews the verdict before it lapses. Create, start and recreate refuse a `none` pod unless the policies (read
before anything is made, and last just before the pod is) and such a recent verdict both hold, running and waiting for the
canary when there is none; check runs the canary again after a minute. The trust assumption: the engine
implements NetworkPolicy as specified on each node; the per-node check below shows it does on a machine's node,
for the canary's destinations, when the machine comes up and at each renewal. Policy APIs a namespaced Role can't read
(AdminNetworkPolicy, Calico's `GlobalNetworkPolicy`, Cilium's policies) can allow what NetworkPolicy denies, so
nothing of theirs may let agent pods out; the canary is the only check on them, and only for its own
destinations. Whether a pod's traffic to its own node is policed is the engine's choice. Policies are live and no
list is atomic with making a pod: a policy an admin adds after that last read applies at once and is reported only
by the next read (at most a minute on, LOOM-211); holding policy edits back would take admission control in the cluster.

**Each machine's node (LOOM-208).** The engine runs on each node and the check's canary lands on one, so an engine
missing from or broken on another node left `none` machines there unconfined and reported running. Now a `none`
machine is `running` only while a canary bound to its own node (`spec.nodeName`, past the scheduler; no node
permissions needed) has said "enforced" there within those 10 minutes; the check's canary counts for the node it
landed on. Until then it is `starting` once its pod is up ("checking network isolation on node …"; a pod not up
yet keeps its own status, such as `creating`), the node's canary starting when a
get, list or health first sees the pod on its node (the renewer knows only pods seen on a node, so one unplaced at
the host's last ask isn't checked until it asks again, and can't be `running` before). A canary that gets out on the node makes each `none` machine there `error`, naming the node
(the pod is left, like any machine in error), withdraws `none` from describe and create (a start of a `none` machine still on the node is refused too), and check reports
`network_policy_not_enforced` for the node (whatever its own canary says) and tries it again with a pinned canary a minute on, until one whose
probe began after the failure's ended says "enforced" (verdicts go by when the probes ran, by the kubelet's
container times, or else by when canaries were started and read; a retry that can't run leaves the node open). A canary that can't run there proves nothing either way: an "enforced" from the last 10 minutes still
stands, and the node is tried again a minute on. The plugin keeps the verdicts current itself: every minute it runs
a canary on each node of its `none` machines whose "enforced" is more than 5 minutes old, whether or not the host
asks, so a machine in use stays `running`; a renewal that gets out turns the machines there to `error`, and with no
"enforced" for 10 minutes they are `starting`. The last gate before a `none` pod is made also refuses it on any
canary that got out since the create began. The verdicts are in the plugin process: a restarted plugin checks each
node again, its `none` machines `starting` meanwhile, and so does a reconfigured one. A request still under way from
the earlier configuration neither reads nor records the new one's verdicts nor starts its canaries, so another
cluster's, namespace's or API server's canary can't certify a node for it. A node's "not enforced" whose probe had ended before its latest
"enforced" probe began, by the kubelet's times, is older news and opens nothing; one that overlapped it, or without
both times, counts. Each canary is a pod in the agents namespace's quota while it
runs: up to one per node being checked plus the check's own, for each plugin configuration (a restart, a rollout's
old and new sidecar, a configure) whose canaries are still live. They aren't adopted across processes; one lives at
most 4 minutes (the 3-minute timeout plus a minute's active deadline; one that never got a node has no deadline,
the kubelet keeping it, and the plugin sweeps those left behind past that age at configure and once a minute), so the quota needs `max_environments` +
(nodes + 1) × the configurations that can overlap: 2 for one restart or rollout, one more per further restart within
4 minutes. Too little room costs only time: a canary that can't be made proves nothing, and the machines stay
`starting`.

**After a machine starts (LOOM-211).** A running `none` machine stays checked: its node by the renewal above, and
the namespace's NetworkPolicies by the read every check, describe and create makes plus one the plugin makes every
minute. Policies found open (one lets a confined machine out, or none isolates it any more) make each `none` machine
`error` ("egress none's NetworkPolicies no longer confine this machine (…)"), as an open node does, until a read finds
them confining again; meanwhile `none` is withdrawn from describe and refused at create, and check reports
`network_policy_allows_egress`. A read that fails proves nothing either way: the last that found them confining
stands for 10 minutes, then the machine is `starting` until one succeeds. A change in the policies (a digest of their
specs) runs the canary of each watched node again at once instead of at the renewal, and again until one started after
the change has run there (one that couldn't run settles nothing); still one canary at a time per node and none within
a minute of the node's last, so the `pods` quota holds and a policy that keeps changing costs at most a canary a minute
per node. *Withdrawn* means exactly this, at the protocol level: the plugin reports the machine `error` (or `starting`
while unverified) with the reason in `targets.get`/`list`/`health`; the host's reconcile (every
`LOOMUX_TARGET_PROBE_INTERVAL`, 5 minutes by default) records it on the machine, where the person sees it, and the host
then refuses to dispatch to it (`error` is left for inspection; a retry is explicit). The pod is neither stopped nor
deleted: an agent may be mid-task with its work in the pod, and whether to destroy an exposed machine is the person's
call, as for a node found open. The plugin's Role can list NetworkPolicies but not watch them, and can't read nodes,
so a list a minute stands in for a watch, and a machine moved to another node is seen at the host's next get. From a
policy opened to the host refusing the machine: up to a minute plus the host's reconcile interval; a `targets.changed`
notification would cut the second part, but the SDK can't send one yet.

**Egress `trusted` (LOOM-226).** An opt-in third class for the machines an admin designates, such as a
hub (the orchestration workspace) that reaches the LAN's VIP and hosts and the tailnet. It is never the default and takes
three locks, each an admin's: the cluster's own NetworkPolicy (e) of §10 item 6 (the plugin makes no
NetworkPolicy, its Role can't), the plugin's setting `trusted_machines` (target names, comma-separated; in a GitOps deployment kept in `LOOMUX_PLUGINS_SEED`, which restores it at every start; empty by
default) and `egress: trusted` asked for at create. `targets.describe` offers `trusted` only while
`trusted_machines` names any, and last; the host never picks it unasked, even if a plugin lists it first, and logs
each such create at warning level with the target's name and id; the plugin logs each trusted pod it makes. A
create, start or recreate of a trusted machine whose name `trusted_machines` doesn't list is refused
(`invalid_params`); taking a name out withdraws it: the machine is `error` ("egress trusted withdrawn"), its pod
left as it is, start and recreate refused until it is destroyed or named again (the configure tells the host at
once, `targets.changed`), and deleting (e) cuts its LAN
and tailnet at once. The pod is labelled `loomux.io/egress=trusted`, which (d) doesn't select and the `none`
checks above ignore: a policy for trusted machines, however wide, never withdraws `none`, and the LOOM-208 node
canaries are `none`'s alone. When `trusted_machines` names any machine and no policy that selects every trusted
machine lets it out beyond kube-dns, check reports `trusted_egress_policy_missing` (warning): such a machine
reaches kube-dns only. The machine shows `egress: trusted` wherever its plugin object does. What (e) opens, the
tradeoff the designation accepts: the internet; all of RFC 1918 but the pod and service CIDRs, so the LAN, its
VIP and other LAN hosts, and the **cluster's nodes**, with the API server's
6443 and the kubelets' 10250 (an agent pod mounts no ServiceAccount token, but anything those ports grant
anonymously is the machine's); and the tailnet's `100.64.0.0/10`, which a pod reaches only if its node routes it
(a subnet router, or the node on the tailnet). It stays closed to other pods (loomuxd, Ceph, other machines),
Services, the link-local metadata address and loopback. An admin who wants less narrows (e) (ports, the nodes'
addresses in `except`); the plugin checks only that some policy lets trusted machines out, not what.

Not enforced:

- `check` returns the problem `network_policy_not_enforced` with severity `warning`, shown on the plugin
  and as a warning on every machine it makes;
- `targets.describe` withdraws `egress_options`, so the UI offers no choice and no machine claims to be
  confined; machines are made as `internet` with the warning attached;
- with `require_network_policy: true` the problem's severity is `error`: `check` fails and no machine can be
  created until an engine is installed. **Production should set it to `true`; TEST may run `false`** while
  the user decides on an engine (§10), with the warning in view.

**Sizes with requests below limits (LOOM-241).** A size is `{cpu, memory, disk}`, the pod's limits, and
requests the same (QoS Guaranteed), unless it gives `cpu_request` and/or `memory_request`, at most the limits:
then the pod is Burstable, placed by what it requests and allowed up to its limits. This is for a cluster
whose nodes' memory is mostly requested already (the cluster on 2026-10-23: 80-88 % on every node, 0.8 to 2.0 GiB
free), where a 4 GiB Guaranteed machine fits no node: the orchestration hub is
`{"cc": {"cpu": "2", "memory": "4Gi", "disk": "40Gi", "memory_request": "1536Mi"}}`. The tradeoff, which
the size's owner accepts: the scheduler counts only the request, so the node can be overcommitted; under node
memory pressure the kubelet evicts pods using more than their request first (a Burstable machine above its
1.5 GiB is among the first, Guaranteed pods last), and the kernel's OOM killer prefers them too. An evicted
machine's pod is `Failed` (`Evicted`), so the machine is `error` until it is started or recreated: a persistent
one keeps its volume (repositories, `~/.claude` and its conversation history), but every tmux session in it,
the hub's own included, is gone. Using more than the limit is an OOM kill as before (the container restarts).
The real fix is memory headroom on the nodes; this makes the machine fit meanwhile. Quota: `requests.*` and
`limits.*` in the namespace's ResourceQuota count separately (§10 item 7), the requests against `requests.*`
and the limits against `limits.*`, so both must have room; and a LimitRange with `maxLimitRequestRatio` (or a
`min` above the request) refuses such a pod at admission (the default LimitRange below has neither).

**Image pull.** The agent image is public on GHCR, like the server's; no `imagePullSecrets`. A private image
would be one more Secret the Role can read and `imagePullSecrets` on the pod. A pod whose image is being pulled
(scheduled, its container `ContainerCreating`, the kubelet's latest image Event `Pulling` with no `Pulled`,
`Failed` or `BackOff` since) is `creating` with "pulling the image on node … (for …)" and `progress:
image_pull` (LOOM-203); a stalled pull is failed by the runtime (containerd's pull progress timeout), so
"Pulling" as the latest word is one still moving. The canary keeps its 3 minutes: one that runs out mid-pull
proves nothing (fail closed) and says it was pulling, and the image the kubelet finishes pulling serves the
next. A first pull can be taken out of the way altogether by pre-pulling the pinned `agent_image` on every
node (a DaemonSet whose container runs `true` from it, plugin README); that is deployment work, as it needs
more than the plugin's namespaced Role.

**Ready signal.** `running` once the pod is `Running` with the container ready (tcp 2222 answering); the
host's target probe (`ssh` + `tmux -V`) then sets `ready`. Both are needed: a pod can be `Running` with sshd
refusing the key (a copy error), which the `test` steps show as `auth` failed, with the pod log named in the
hint.

**RBAC it needs** (the plugin's ServiceAccount, in the agents namespace only): `pods` (create, get, list,
watch, delete), `pods/log` (get), `persistentvolumeclaims` (create, get, list, delete), `secrets` (create,
get, list, update, delete; update carries a recreate's new spec), `events` (list), `services` (get: `check`
warns when the headless Service is missing, or when it can't tell), `networking.k8s.io` `networkpolicies` (list:
the deny-all check, LOOM-201). The cluster's manifests grant all but `networkpolicies list`,
which they must gain before a plugin with the deny-all check is deployed (without it `none` is withdrawn and
check reports `network_policy_check_failed`). The kind Role CI runs the plugin under (`deploy/test/kind/`)
grants exactly this, so a verb it needs and the Role lacks fails the integration test.

## 9. The Docker plugin (LOOM-180)

**Packaging.** Module `plugins/docker`, `cmd/loomux-plugin-docker`, bundled, released and imaged like the
Kubernetes plugin. Pure Go: `golang.org/x/crypto/ssh` for the connection to the docker host,
`golang.org/x/net/proxy` for a SOCKS5 hop, the Engine API over plain `net/http` (no Docker client library:
the handful of endpoints used are small and the plugin controls every request).

**Configuration** (`config_schema`):

| Field | Meaning |
|---|---|
| `engine` | `ssh://user@host[:port]` (the docker host; the user must be in the docker group, which is root on that host and is said so in the field's description) or `unix:///var/run/docker.sock` for a plugin running on the docker host itself |
| `ssh_private_key` (`x-secret`, `x-format: ssh-private-key`) | the plugin's **own** key to the docker host, generated by the host's **Generate** button or pasted; its public half is shown to append to the host's `authorized_keys`. The plugin never uses loomuxd's managed keys |
| `ssh_host_key` | the docker host's pinned host key line. Empty at first: `check` then returns the problem `host_key_unpinned` with the scanned type and fingerprint, and the UI's **Trust this key** writes it to the config, the LOOM-114 pattern reused |
| `proxy` (`x-format: socks5-url`, optional) | `socks5://127.0.0.1:1055` when the docker host is only on the tailnet and the plugin runs in the pod |
| `bind_address` | the docker host's address the agent containers publish 2222 on (its tailnet IP; `127.0.0.1` for a local engine) and what created machines' `host` becomes |
| `ssh_proxy` | `default` or `none`: how the **host** reaches the created machines (through `LOOMUX_SSH_PROXY` or directly), reported by `targets.describe` |
| `agent_image`, `sizes`, `max_environments` | as for Kubernetes |
| `port_range` (optional, LOOM-220) | `LO-HI` in 1024-65535, at least `max_environments` ports: the host ports machines publish sshd on, for a docker host whose firewall or tailnet ACL allows only those. Empty: Docker's ephemeral range |

**Transport.** The plugin dials SSH (pinned host key, its own key, through the proxy if set), runs `docker
system dial-stdio` on the host, and speaks the Engine API (HTTP) over that session's stdio, the same thing the
Docker CLI's `ssh://` contexts do. One multiplexed SSH connection per plugin instance, reconnected on loss; a
loss without a close (a tailnet path change, a NAT timeout) is found by keepalives and by a session that
doesn't open within its bound, either of which drops the connection for the next call to dial anew. The
handshake asks for the pinned key's type, so the ed25519 line people copy from `known_hosts` pins a host that
also has an RSA key.

**Objects per machine**, labelled like the pods (`loomux.io/*` labels on Docker objects):

| Object | Name | Notes |
|---|---|---|
| Network | `loomux-agents` (shared, created once per host) | user-defined bridge, `com.docker.network.bridge.enable_icc=false` (no container-to-container). No `--internal` network: Docker publishes no port on one, so an egress-`none` machine's sshd would be unreachable (found at implementation); **`egress: none` is withdrawn** and the plugin declares no `targets.egress_policy` |
| Volume | `lx-<id>-ssh` | the record: sshd's two files, the spec and the port as labels (see Bootstrap) |
| Volume | `lx-<id>-data` | only for `persistent: true`; an anonymous volume otherwise |
| Container | `lx-<id>` | below |
| Container | `lx-<id>-init` | transient: probes the port, writes the record's files; removed in the same call |

**The container**: image `<agent_image>`, `--user 10002:10002`, `--read-only`, `--tmpfs
/tmp:size=1g,mode=1777`, `--tmpfs /run/loomux:size=1m,mode=1777` (Docker mounts a tmpfs root-owned 0755
otherwise, and the entrypoint runs as the agent), `--cap-drop ALL`, `--security-opt no-new-privileges:true`,
the daemon's default seccomp profile (`seccomp=default` isn't a value the API takes; `check` warns when the
daemon runs without seccomp), `--pids-limit 512`, `--init` (sshd is process 1 and reaps nothing: orphans
would pile up as zombies against the pids limit), `--memory`/`--cpus` from the size, `--mount
type=volume,source=lx-<id>-ssh,target=/etc/loomux/ssh-src,readonly`, `--mount
type=volume,source=lx-<id>-data,target=/data`, `--network loomux-agents`, `--publish
<bind_address>:<port>:2222` with **the port fixed** (a `HostPort` of 0 is allocated anew at every start, found at
implementation; so `create` probes one once with the helper published on `<bind_address>:0:2222`, reads it
back from `inspect`, removes the helper and bakes the port into the record and the container; a probe landing
on a port a stopped machine of this instance has fixed is repeated, and a port found taken at start rebuilds
the record with a fresh probe; with a `port_range` the plugin walks the range from its low end instead, skipping
ports its records fix and having the helper publish each candidate until one binds, with choosing and recording
under one lock), a health check `bash -c 'exec
3<>/dev/tcp/127.0.0.1/2222'` every 5 s standing in for the readiness probe (`running` means healthy),
`--restart unless-stopped`, env `HOME`, `CLAUDE_CONFIG_DIR`, `TZ` as for the pod, labels as above. Nothing
from the host is mounted; `/var/run/docker.sock` is never passed. The image isn't pulled by the engine: a
missing one is pulled by the plugin in the background, `create` (and `recreate` onto a new image, and `start`
remaking a lost container) answering `creating`/`recreating`/`starting` with the phase ("pulling the image")
after 20 s and finishing when the pull ends; a destroy or a recreate cancels a making in progress and waits
for it.

**Bootstrap without Secrets.** Docker (outside Swarm) has no Secret object, and `PUT /containers/{id}/archive`
is refused on a `--read-only` container ("container rootfs is marked read-only"; found at implementation,
Docker 29.8). So the files go into a named volume, **`lx-<id>-ssh`, the machine's record** (the Secret's
analogue): the plugin creates it with labels carrying the spec without key material, the creation time and the
fixed ssh port, then uploads a tar with `host_ed25519` and `authorized_keys` (0400, uid 10002) into it through
a transient helper container `lx-<id>-init` that mounts the volume read-write and is never started (the
daemon does extract into a created container's volume). The machine's container mounts the volume read-only
at `/etc/loomux/ssh-src`; the entrypoint copies the files to `/run/loomux/ssh` (tmpfs) exactly as in the pod.
While the record exists the machine exists: `stopped` when its container is gone and its data volume stays,
`lost` otherwise. A `recreate` remakes the record and uploads again; `start` of a persistent machine whose
container is gone makes the container again from the record.

**Lifecycle mapping.** `create` = image (pulled if missing), network (get-or-create), the port probed, the
record volume with its files, the data volume, the container, start. `stop` = `stop` (the container and its
published port stay; the port is fixed on first create and recorded in the record, so the target's `ssh_port`
never changes). `start` = `start`, or the container again from the record when it is gone and the data volume
stays. `recreate` = `rm` the container and the record, make both again with the same name, port and data
volume. `destroy` = `rm -f` the container and any helper, remove the data volume, then the record (last, so a
crash in between leaves a record the host's reconcile destroys again). `health` = `inspect` state, health
check, exit code, restart count, and the container's last log line for an error. `list` = records by label.
Orphan cleanup = records with this instance's label and no row.

**What Docker can't give**, declared in the manifest's description and shown at install: no NetworkPolicy
(the LAN is reachable from a container; and since a port published on an `--internal` network isn't mapped
at all, there is no `egress: none` either: the plugin offers no egress choice), no quota beyond per-container
limits (so `max_environments` matters more), no PSA (the plugin asserts its own flags instead, and a test pins
them), and the docker host's own security is the user's.

## 9a. The Proxmox VE plugin (LOOM-329): design for approval

**Status:** draft for the owner's approval, 2026-12-10 · **Ticket:** LOOM-329 (child of LOOM-177), issue #579 (the
Proxmox plugin) · No code before this section is approved. Lettered 9a so §10–§14, which code comments and plans
cite, keep their numbers.

A first-party target-provider plugin for Proxmox VE. Loomux makes a dedicated agent machine as a Proxmox guest,
either a QEMU VM or an unprivileged LXC container, through the Proxmox VE REST API. The guest becomes an ordinary
managed SSH target, the same way §8 makes a pod and §9 a container. Everything upstream of the target (§1.9, §2) is
unchanged, and so is the protocol.

**Sources.** Proxmox facts below cite the Proxmox VE API schema (the API viewer,
<https://pve.proxmox.com/pve-docs/api-viewer/>: each endpoint's description and its `permissions` check, read
2026-12-10) and the admin guide at version 9.3.1: User Management
(<https://pve.proxmox.com/pve-docs/chapter-pveum.html>), QEMU/KVM (`chapter-qm.html`), Containers
(`chapter-pct.html`), Storage (`chapter-pvesm.html`), High Availability (`chapter-ha-manager.html`), Firewall
(`chapter-pve-firewall.html`), SDN (`chapter-pvesdn.html`), the API overview
(<https://pve.proxmox.com/wiki/Proxmox_VE_API>) and Certificate Management
(<https://pve.proxmox.com/wiki/Certificate_Management>). Endpoints are written as the API viewer writes them,
under `https://<host>:8006/api2/json`. Host names are placeholders (`pve.example.com`, `node-a`) and addresses are
from the documentation range `192.0.2.0/24`.

### 9a.1 Decided (owner, 2026-11-30)

| # | Question | Decision |
|---|---|---|
| 1 | Guest kind | **Both**: a QEMU VM or an unprivileged LXC container, chosen per target |
| 2 | How the agent environment gets in | An **operator-built template** for each kind that mirrors `ghcr.io/loomux/agent`. `recreate` and `update_available` track a **template version**, not an image digest. The template recipe is part of the deliverable (`plugins/proxmox/README.md`) |
| 3 | Which operations | The **full lifecycle** (create, get, list, start, stop, recreate, destroy, health) on guests in the plugin's own pool and carrying its tags. **No protocol change** |
| 6 | Multi-node | **Cluster-aware placement**: one plugin instance covers a cluster; the plugin picks the node for each new guest and follows HA moves |

Out of v1: adopting guests that already exist, snapshots, an egress policy, and migrations the plugin starts itself
(it only follows the ones HA makes).

Two consequences of "no protocol change", stated here so they aren't found at implementation:

- **The guest kind is in the size.** `targets.create` carries a size, persistence and egress, but no kind field. So
  the plugin's sizes are per kind (`vm-small`, `vm-large`, `lxc-small`, …), each configured with its kind, and the
  UI's size cards are the kind choice. A `kind` field in the spec would be a protocol addition, and the decision
  rules it out.
- **The "image" is the template version.** The host compares the image string `targets.describe` reports with
  the one the machine was made with (`providers/manager.go`, `UpdateAvailable`); the string is free text, bounded
  at 512 bytes. The plugin reports `loomux-agent-template@<template_version>` for both kinds, and returns the same
  string as `image_digest` (Proxmox has no digest). When the operator builds new templates and raises
  `template_version`, every machine shows `update_available`, and `recreate` moves it onto the new template.

### 9a.2 What the plugin is

**Packaging.** Module `plugins/proxmox` with `cmd/loomux-plugin-proxmox`, like §8 and §9. Pure Go, with the
Proxmox REST API over plain `net/http`, as §9 does with the Engine API: the plugin uses a small set of endpoints
and controls every request. It serves stdio with no arguments and a socket with `--listen`. How it ships is open
question 11.

**Client.** Proxmox authenticates the plugin with an API token in the header
`Authorization: PVEAPIToken=USER@REALM!TOKENID=UUID`. Token requests need no CSRF token ("API tokens do not need
CSRF values for POST, PUT or DELETE", API overview). Any node's API serves the whole cluster, so the configuration
takes a list of API URLs, and the plugin uses the first that answers. Writes that take time (clone, create, start,
shutdown, delete, move disk) return a task id (UPID), and the plugin polls `GET /nodes/{node}/tasks/{upid}/status`.
That endpoint needs `Sys.Audit` only for tasks the caller doesn't own, so the plugin's own tasks need nothing
extra. `check` reads `GET /version` and refuses a Proxmox VE older than the minimum: 9.0 for VMs (the
`VM.GuestAgent.*` privileges the role uses) and 9.1 for containers (open question 12).

**Configuration** (`config_schema`):

| Field | Meaning |
|---|---|
| `api_urls` | `https://pve.example.com:8006`, or several comma-separated (one per node) |
| `token_id` | `loomux@pve!agents`: a dedicated service user and its token (open question 4) |
| `token_secret` (`x-secret`) | the token's UUID; optional in the sidecar form when the secret is mounted as a file (open question 8) |
| `tls_ca` / `tls_fingerprint` | how the API's certificate is verified (open question 4) |
| `pool` | the resource pool machines are made in, `loomux-agents` by default. The operator creates the pool; the plugin never needs `Pool.Allocate` |
| `nodes` | the nodes it may place guests on, comma-separated; empty means every online node |
| `template_version` | the version of the templates to use, `0.4.7` say (see 9a.3) |
| `template_pool` | the pool holding the VM templates, `loomux-templates` by default. A VM template is found by its name, `loomux-agent-<template_version>`: one on shared storage, or one copy per node |
| `template_storage` | the storage holding the container template, the volume `vztmpl/loomux-agent-<template_version>.tar.zst`, looked up on each node (`GET /nodes/{node}/storage/{storage}/content`) |
| `kinds` | `vm`, `lxc` or both: which kinds this instance offers; a kind whose template no allowed node has is withdrawn and `check` says why |
| `vmid_range` | the VMIDs this instance may give its guests, `9100-9131` say: at least `max_environments` + 1, reserved for it (9a.2) |
| `storage` | where the guests' disks go |
| `network` | bridge or VNet, VLAN tag, and the addressing (open question 7) |
| `ssh_proxy` | `none` or `default`: how the host reaches the guests, as in §9 |
| `sizes`, `max_environments` | as for Docker, plus each size's `kind` (`vm` or `lxc`) |
| `attach_authorized_keys` | optional public keys a person attaches with (open question 10) |

**Objects per machine.** One guest, named `lx-<id>` (guest names take the `dns-name` format, which `lx-<id>`
meets). It is a member of `pool`, and its **marker** is the first line of its description, `loomux:i=<instance
id>,e=<environment id>`, plus `,s=1` once the plugin has started the guest for the first time (set just before that
start), and `,r=next` or `,r=boot` on a recreate's new guest (9a.4). The marker goes in with the call that
makes the guest, as do the pool and the name: the clone and the container create both take `pool`,
`name`/`hostname` and `description`. So no guest of the plugin's exists, even for a moment, without them. The guest
also carries the tags `loomux`, `loomux-i-<instance id>` and `loomux-e-<environment id>`, for people and for
filtering in the Proxmox UI. They go in with the create for a container and one call later for a VM, so ownership
never depends on them. The rest of the description is `Loomux machine <target name>` (text only: no host, user or
key material). Two disks:

- the root disk, from the template;
- for `persistent: true` only, a separate data disk mounted at `/data` (a VM's `scsi1`, a container's `mp0`),
  sized by the size's `disk`.

Unlike a pod, a Proxmox guest's root disk survives a stop. So the split exists for `recreate`, which replaces the
root disk and keeps `/data`. `persistent: false` gives no data disk: `/data` is a directory on the root disk, owned
by `agent` in the template, and gone with the guest. The host already refuses `stop` for an ephemeral machine, which
keeps "a stop is a destroy" true. A persistent guest's data disk is made empty. A VM's arrives as a raw block
device, so the template's first-boot unit makes a filesystem on it only if it has none, and mounts it at `/data`. A
container's `mp0` comes with a filesystem, mounted by Proxmox. In both, the unit then creates `/data/work` and
`/data/home` owned by `agent` if they are missing, before sshd starts.

**VMIDs.** The plugin makes guests only with VMIDs from its own `vmid_range` (`9100-9131`, say), reserved for this
instance: at least `max_environments` + 1 ids, the spare for a recreate. It doesn't use `GET /cluster/nextid`. A
clone or create onto a VMID that exists fails, and Proxmox makes that check for the whole cluster. So a VMID is a
claim no two processes can both win, and guests themselves record which ids are taken. The plugin tries the lowest
id in its range that its pool's guests don't hold, and moves on to the next when the call fails because the id
exists. Under question 7's recommendation, the address comes from the VMID, so it is claimed by the same call.

**Ownership checks.** Proxmox reuses VMIDs. Tags and descriptions are "only meta information" (`qm.conf`), which
anyone with `VM.Config.Options` on the guest can change. So the plugin keeps the VMID only as a hint. Before any
write it re-reads the guest's configuration and requires all three: membership of `pool`, the name `lx-<id>`, and a
marker naming this instance and environment. A guest that fails is `not_found` to the host, never changed. `list`
takes the pool's guests named `lx-*` from `/cluster/resources` and reads each one's marker. The pool's ACL (question
4) is the boundary Proxmox enforces. The marker tells this instance's guests apart from another Loomux instance's in
the same pool, as the Kubernetes label does (§1.9).

**Placement** (decision 6). For a new guest the plugin reads `GET /cluster/resources` (type `node`, plus the pool's
guests). From the allowed, online nodes that can see `storage`, the template and the network, it picks the one with
the most free memory. On a tie it picks the one with fewer of this instance's guests. A VM template can be cloned
onto another node only from shared storage ("Target node. Only allowed if the original VM is on shared storage", the
`target` parameter of `POST /nodes/{node}/qemu/{vmid}/clone`). So the plugin looks for the VM template by name
(`template_pool`), using one on shared storage or the copy on the chosen node. It looks for the container template on
`template_storage` as each node sees it, and `check` names the nodes that have neither at `template_version`.

**Following HA moves.** The plugin finds each guest by its name and marker in `/cluster/resources` on every `get`,
`list` and `health`, so a guest that HA recovered on another node is found there. Its address is unchanged under
static addressing; under DHCP it is read again, and the host re-pins a changed address (`providers/manager.go`,
`apply`). The plugin **doesn't make guests HA resources**: `POST /cluster/ha/resources` needs `Sys.Console` on `/`,
far beyond its pool. An operator who wants HA for agent machines adds them by hand or by rule. The README says so,
since decision 6 assumed HA would just happen.

### 9a.3 The templates and the bootstrap

**The template contract** is §3's image contract, ported to a guest: user `agent` (uid 10002, `$HOME=/data/home`,
`CLAUDE_CONFIG_DIR=/data/home/.claude`), sshd on 2222 run as `agent` with §3's `sshd_config`, `HostKey` and
`AuthorizedKeysFile` under `/run/loomux/ssh`, and tmux, python3, git and the three agent CLIs at the image's pinned
versions. sshd doesn't start until the bootstrap files are in place (below). Two recipes go in the README. Each names
its template for the version, `loomux-agent-<version>`: the VM template's name, and the container template's volume
`loomux-agent-<version>.tar.zst`. A storage volume carries no tags, so the name is what identifies the version:

- **LXC:** the agent image's root filesystem exported to a `vztmpl` archive (`docker export` of the pinned
  `ghcr.io/loomux/agent@sha256:…`, compressed), plus a small init that copies the bootstrap and starts sshd. This
  mirrors the image byte for byte. The archive is uploaded with `POST /nodes/{node}/storage/{storage}/upload`
  (content `vztmpl`).
- **VM:** a Debian cloud image with the same packages and pins installed by the same steps as
  `deploy/agent/Dockerfile`, plus `qemu-guest-agent` and a cloud-init drive (used only for the address, question
  7), then converted with `POST /nodes/{node}/qemu/{vmid}/template`.

The VM recipe can't be the image's bytes (it needs a kernel and an init), so it repeats the Dockerfile's steps. A
CI check that diffs the package list against the image would keep the two from drifting. That is follow-up work,
not v1.

**Bootstrap** (§2.2, the host's key pair and `authorized_keys`, pinned before the guest exists). The Proxmox API has
no generic "put this file in the guest". `pct push` is a node CLI command with no API endpoint, and cloud-init's
custom user-data (`cicustom`) must be a snippet file on a snippets storage, while the API's upload accepts only
`iso`, `vztmpl` and `import` content. So each kind needs its own route, and the container route is open question 12.

- **VM: the guest agent writes the files.** After `start`, the plugin waits for `POST
  /nodes/{node}/qemu/{vmid}/agent/ping`, then writes `/etc/loomux/ssh-src/host_ed25519` and `authorized_keys` with
  `POST /nodes/{node}/qemu/{vmid}/agent/file-write` (privilege `VM.GuestAgent.FileWrite` on `/vms/{vmid}`). Last, it
  writes `/etc/loomux/ssh-src/ready`, holding the two files' sha256 sums. A systemd path unit in the template waits
  for `ready`, and the copy below runs only once both files match their sums. If they don't, it waits for the next
  write. A retry rewrites all three, `ready` last, so a half-finished write is never used. The key material never
  enters Proxmox's configuration.
- **Container: see open question 12** for the options. The recommendation is the container's runtime environment
  (`env` on `POST /nodes/{node}/lxc`), which the template's init writes to `/etc/loomux/ssh-src` on first boot and
  the plugin then removes from the configuration.

**Every boot**, for both kinds, starts from `/etc/loomux/ssh-src`: a root-owned 0700 directory on the guest's root
disk, holding the files at 0600, readable by root alone. A boot unit, run as root, copies them into
`/run/loomux/ssh` (a tmpfs): the directory is `agent`'s at 0700, and the files are `agent`'s at 0600. sshd runs as
`agent` (§3), so it needs to own what it reads, and sshd refuses a private host key that others can read. The same
modes satisfy `StrictModes` for `authorized_keys`. Then the unit starts sshd. That is §3's entrypoint, split into a
root step and an `agent` step. So a stop and start, a reboot or an HA recovery needs nothing from the plugin. A
recreate makes a new root disk and bootstraps again from the host's spec, which carries the same host key.

### 9a.4 Lifecycle mapping

| Operation | VM | Container |
|---|---|---|
| `create` | pick a node; claim a VMID from `vmid_range` (9a.2), which under question 7 A is also the address; clone the template with `pool`, `name` `lx-<id>` and the marker in `description`, in one call (`POST /nodes/{node}/qemu/{vmid}/clone`, linked when the storage allows); then set cores, memory, tags, `protection`, `net0`, `ipconfig0` and, if persistent, the data disk (`POST /nodes/{node}/qemu/{vmid}/config`); start; bootstrap; `running` | pick a node; claim a VMID; one `POST /nodes/{node}/lxc` with the template, `unprivileged=1`, `pool`, `hostname`, the marker, tags, cores, memory, root disk, `mp0` (`/data`, if persistent), `net0` and the bootstrap; start; `running` once the bootstrap is cleared (question 12) |
| idempotency | each step is get-or-set, resumed from what the guest shows. A crash before the clone's task starts leaves nothing. A crash at any point after it leaves a guest in the pool with name and marker, which the retry finds and completes: config, start and bootstrap are each repeated only if missing. A clone task that failed leaves a guest (if any) that the retry destroys and makes again. A VMID that turns out to exist is retried with the next free one. One create per machine at a time is the host's guarantee (one job per environment, `startJob`, under the environment's lock), and the plugin serializes calls per environment id as well. Should two guests with one environment's marker still exist, the `r=next` marker alone tells the two cases apart, because a recreate keeps exactly one guest marked `next` for as long as it has two (9a.4, `recreate`). **A pair with a `next` guest** is a recreate's, and only the recreate rules below touch it. **A pair with none** is a duplicate create (two plugin processes in a rollout, say). A guest never starts while it has such a sibling that is started (`s=1`) or has a lower VMID: it is destroyed instead, before it has run. Once both have started (two processes that checked at the same moment), either may have been reported and used, so the plugin destroys neither. It reports the machine `error` ("two guests for one machine: VMIDs … and …; delete the unused one in Proxmox, then Start") and leaves the choice to a person. Nothing the plugin does destroys a guest that has started | the same, with one call to resume from instead of two |
| `stop` | `status/shutdown` with a timeout, then `status/stop` | the same on `/lxc` |
| `start` | `status/start`. The host key is already on the disk | the same |
| `recreate`: new template version | persistent: (1) a new guest from the new template, on the old one's node, with a VMID of its own and the marker `r=next`; a guest marked `next` is never started. (2) The old guest stopped, and its data disk moved to the new one (`POST /nodes/{node}/qemu/{vmid}/move_disk` with `target-vmid` and `delete=1`). The volume is renamed for its new VMID, so (3)'s `destroy-unreferenced-disks` can't reach it, which the end-to-end test asserts. (3) The old guest destroyed. (4) `r=next` replaced by `r=boot` on the new guest, now the only one. (5) The new guest configured for its own address, started and bootstrapped with the same host key, and only then `r=boot` dropped. The host follows the new address and re-pins it with the same key (`apply`). *Recovery* reads where the data disk is, the one fact a single Proxmox task changes: the guest holding it is the machine. The host sends `targets.recreate` once, and its reconcile only follows what the plugin reports (`reconcileKnown`). So a plugin that restarts mid-recreate no longer has the spec, and with it the host key the new guest needs. It then reports the machine `error` ("a recreate was interrupted; Retry finishes it") and leaves its guests as they are (two, or the one marked `boot`), nothing more started. Either way the host goes on from `error` brings a spec back. Retry (a recreate, §6) sends it in `targets.recreate`. Start answers `targets.start` with the same `error`, and the host then sends `targets.create` with the spec (`Manager.Start`). A `create` or `recreate` for an environment whose guests include a `next` or `boot` one resumes that recreate; it never makes a fresh guest. The recreate resumes: from (2) while the old guest still holds the disk, from (3) once the new one does, from (4) once the old one is gone, from (5) while the one guest left is marked `boot`. Only then is the other guest destroyed, so neither the requested template nor `/data` is dropped. Until the recreate has finished, the machine is `recreating` or `error`, never `running` on the old template. Ephemeral: the old guest destroyed, then a new one made, so the two never overlap | the same with `POST /nodes/{node}/lxc/{vmid}/move_volume` (`target-vmid`, `delete=1`) |
| `recreate`: another size | the host's recreate always carries the configured image, so a spec whose template version differs from the guest's takes the row above, with the new size applied to the new guest. Only with the same version is it **in place, for the same kind**: cores and memory are set in the config, then the guest reboots. A larger `disk` grows the data disk, or for an ephemeral machine (no data disk) the root disk, which holds its `/data` (`PUT /nodes/{node}/qemu/{vmid}/resize`). A smaller one is refused, since Proxmox only extends volumes ("Extend volume size"). **Of the other kind (VM ↔ container):** refused (`invalid_params`, "a machine's kind can't change; make a new machine"). A VM disk and a container volume aren't interchangeable, and the host's recreate offers no way to carry `/data` across | the same, with `PUT /nodes/{node}/lxc/{vmid}/resize` |
| `destroy` | clear `protection`; stop; `DELETE /nodes/{node}/qemu/{vmid}` with `purge=1` ("Remove VMID from configurations, like backup & replication jobs and HA") and `destroy-unreferenced-disks=1`, so the guest and all its disks go | `DELETE /nodes/{node}/lxc/{vmid}` with `purge=1` and `destroy-unreferenced-disks=1` |
| `get` / `list` | `GET /cluster/resources`: the pool's guests named `lx-*`, each one's marker read from its config; status, node, uptime | the same |
| `health` | the guest's status and the guest agent's ping; the last failed task's message as `reason` | status; the last failed task's message |
| orphans | guests with this instance's marker and no row, destroyed after 24 h (§1.9). A guest without the marker, or outside the pool, is never touched | the same |

**Ready signal.** The plugin's `running` means the guest runs and its bootstrap is done; it says nothing about SSH.
Reachability is the host's to verify, as for every plugin (§1.9, step 3). After `running`, the target probe (`ssh`
+ `tmux -V`) runs, and the target's `ready` ("the target's latest probe, newer than its last change, reached it and
ran tmux", `api/server.go`) is true only once it passes. A guest that is running but refuses the key shows `auth`
failed in the `test` steps, with "the guest's journal" in the hint.

**Capabilities declared:** `targets.create`, `targets.stop_start`, `targets.recreate`, `targets.persistent`,
`targets.ephemeral`. Not `targets.egress_policy` (out of v1, as for Docker). `targets.attach_commands` and
`targets.attach_read_only` depend on open question 10.

### 9a.5 Open questions for the owner

Numbered as on LOOM-329 (1, 2, 3 and 6 are decided above). Each has options and a recommendation; **the choice
is the owner's.** Question 12 is new: it came out of reading the API and must be settled before code.

**4. Auth: the role, the ACL paths, TLS.**

*Role and ACLs.* A dedicated user (`loomux@pve`, no password) with a **privilege-separated** token. Privilege
separation is Proxmox's default for new tokens, and the token's "effective permissions are calculated by
intersecting user and token permissions" (User Management, "API Tokens"). Tokens can carry an expiry. Each row below
is the `permissions` check the API schema gives for the calls of 9a.4:

| Call | Privilege, path |
|---|---|
| create a VM or container in the pool, destroy it (`purge`, `destroy-unreferenced-disks` included) | `VM.Allocate` on `/pool/{pool}` (create), `/vms/{vmid}` (destroy) |
| clone a template | `VM.Clone` on the template's `/vms/{vmid}`, and `VM.Allocate` on the pool for the new guest |
| disks, cores, memory, network, options (tags, description, protection), cloud-init | `VM.Config.Disk`, `.CPU`, `.Memory`, `.Network`, `.Options`, `.Cloudinit` |
| recreate's disk move to the new guest; growing a disk | `VM.Config.Disk` on the old guest, and "the permissions on the target VM as well" (`move_disk`, `move_volume`); `VM.Config.Disk` (`resize`). Both guests are in the pool |
| start, stop, shutdown | `VM.PowerMgmt` |
| read a guest's config and a container's addresses | `VM.Audit` |
| guest-agent ping and network interfaces; the VM bootstrap | `VM.GuestAgent.Audit`; `VM.GuestAgent.FileWrite` |
| disk space on a storage; finding the container template | `Datastore.AllocateSpace` on `/storage/{storage}`; `Datastore.Audit` on the template storage (listing its content takes either) |
| use a bridge or VNet | `SDN.Use` on it (`/sdn/zones/<zone>/<vnet>`, or the local bridge under `/sdn/zones/localnetwork/`) |
| node load for placement | `Sys.Audit` on `/nodes` (read-only; what `/cluster/resources` shows depends on the caller's privileges, so the end-to-end test confirms it) |

- **A (recommended): one custom role `LoomuxAgents`** with exactly the privileges above, granted on `/pool/<pool>`,
  plus `VM.Clone`+`VM.Audit` on the VM template (kept in a pool of its own), `Datastore.AllocateSpace`+
  `Datastore.Audit` on the disk storage and `Datastore.Audit` on the container template's storage, `SDN.Use`
  on the one network, and `Sys.Audit` on `/nodes`. Pool members inherit the pool's ACL, so
  new guests are covered as they are made. `check` reads `GET /access/permissions` (a token may read its own) and
  names each missing privilege by path, which is what the acceptance criterion asks. The end-to-end test (9a.7) runs
  under exactly this role, as §8's kind job runs under its Role, so a check the schema doesn't spell out (a
  `purge` that also touches backup-job or HA configuration, say) fails the test rather than a user's install. Nothing
  in the role reaches HA, backup jobs or anything outside the pool, the storages, the network and node status.
- **B: built-in roles**: `PVEVMAdmin` on the pool, `PVEDatastoreUser` on the storages and `PVESDNUser` on the
  network. Less to write, but it adds `VM.Console`, `VM.Migrate`, `VM.Backup`, `VM.Snapshot` and
  `VM.GuestAgent.Unrestricted` (arbitrary commands in every guest of the pool), none of which the plugin uses.
- **C: an administrator token on `/`.** Rejected: one leak is the whole cluster.

Either way, the token may use the templates but not change or delete them: the VM template sits outside the
machines' pool, and the container template is a storage volume. Removing a volume takes `Datastore.Allocate` on its
storage, and uploading a template takes `Datastore.AllocateTemplate` (the API schema's checks for `DELETE
/nodes/{node}/storage/{storage}/content/{volume}` and `.../upload`). The role has neither, so the template is
read-only to the token even on the storage where it allocates disks.
An OpenID Connect realm for people logging in to Proxmox doesn't change any of this: the token belongs to the
service user.

*TLS.* Each cluster "creates by default its own (self-signed) Certificate Authority", and each node's default
API certificate is signed by it. The CA file has to be copied out of band: "There is no API or web interface
endpoint for downloading the file" (Certificate Management). A node can instead use a custom or ACME certificate.

- **A (recommended): `tls_ca`, a PEM bundle**, normally the cluster's `pve-root-ca.pem`. One value covers every
  node, including nodes added later, and survives node-certificate renewal. With ACME or another public CA,
  `tls_ca` stays empty and the system roots apply. Host names are always verified.
- **B: `tls_fingerprint`, pinned per node**, with the "Trust this key" flow §9 uses for `ssh_host_key`: `check`
  returns `tls_unpinned` with the presented fingerprint, and the UI writes it. It needs no file copy, but it needs
  one pin per node and breaks at each renewal.
- **Both A and B as alternatives.** Offer A as the default and B for a single node without the CA file at hand.
  Recommended if the owner wants the §9-style flow.

There is no "skip verification" option in any variant.

**5. Machines as targets.**

- **A (recommended): every guest the plugin makes is a Loomux target**, as with every plugin. The host writes the
  target row before the guest exists (§1.9), so a guest without a target can't come from the plugin.
- **B: also show the pool's other guests, read-only.** That needs a protocol and capability addition
  (`targets.list` returns only the plugin's own), which decision 3 rules out for v1. An existing guest can be
  added today as a registered host (LOOM-138).

**7. Network and addressing.** Where guests attach, how they get an address, how loomuxd reaches them.

- **A (recommended): static addresses tied to the VMIDs**: an `ip_range` the same size as `vmid_range`
  (`192.0.2.32-192.0.2.63/24` beside `9100-9131`, with `gateway` and `nameserver`), both reserved for this instance,
  on a network reserved for agent machines: a VLAN (a bridge and a tag) or an SDN VNet (below). The guest with VMID
  `9100 + n` gets address `192.0.2.32 + n`. It is set at create: `ipconfig0` for a VM, through Proxmox's own
  cloud-init with no snippet, and `net0: ip=<cidr>,gw=<gw>` for a container.
  - **The VMID is the claim** (9a.2). Proxmox refuses a second guest with an existing VMID across the whole cluster,
    so within an instance two creates, two plugin processes (a rollout's old and new sidecar) or a crash can't hand
    out one address twice. There is no lock and no state of the plugin's own. A crash leaves the claim on a guest,
    which is either resumed or destroyed as an orphan, and that releases it.
  - The address stays the same across stop, start and HA moves, and needs no guest agent to read back. A recreate
    moves the machine to a new guest with a new VMID (9a.4), so its address changes then, and the host follows and
    re-pins it.
  - The cost is two ranges per instance: addresses kept out of the network's DHCP pool, and VMIDs kept out of
    Proxmox's own numbering. **Disjoint ranges across instances are the operator's prerequisite**: the VMID claim
    makes an address unique within an instance, not between two instances configured with overlapping
    `ip_range`s. `check` catches a misconfiguration once a guest exists. It reports `range_shared` (an error, and
    creates refused) when another instance's guest in the pool holds a VMID in this `vmid_range`, or an address in
    this `ip_range` (read from its `net0`/`ipconfig0`). It reports `range_mismatch` when the two ranges differ in
    size. Hosts outside Loomux in the address range are
    the operator's to keep out. The plugin can't see them, and a stranger answering at a claimed address is still
    refused by the pin.
- **B: DHCP, address read back.** A VM through `GET /nodes/{node}/qemu/{vmid}/agent/network-get-interfaces`
  (`VM.GuestAgent.Audit`), a container through `GET /nodes/{node}/lxc/{vmid}/interfaces` (`VM.Audit`). Nothing to
  reserve, but a lease can move. The host follows a moved address and the pin keeps a stranger who got the old lease
  from answering (host-key mismatch), but the machine is unreachable until the next reconcile. The address template
  is a placeholder until the first read, like §9's port.
- **C: an SDN Simple zone with Proxmox's own DHCP and IPAM.** Proxmox documents it as "in tech preview", so not
  for v1.

Under A or B the address template is a placeholder, `lx-{id}.invalid`: it passes the host grammar, and `.invalid`
resolves nowhere, so nothing is reached before the plugin reports the real address and the host re-pins it. With a DNS
server that registers guests, `lx-{id}.<domain>` would be exact from the start; that is an extra setting, not an
option of its own.

*How loomuxd reaches them:* `ssh_proxy: none` when loomuxd routes to that network, `default` through
`LOOMUX_SSH_PROXY` otherwise, as in §9. *Egress:* no `targets.egress_policy` in v1 (decided). The machines reach
whatever their network reaches, which the install screen and the README say, as §9's "What Docker can't give"
does. **Put agent guests on their own VLAN or VNet, with the network's firewall in front.** Proxmox's per-guest
firewall (rules and options per guest under `VM.Config.Network`, enabled at datacenter level first) is how a later
egress policy would work.

**8. Where the token lives.**

- **A: the host-encrypted plugin configuration** (`x-secret`, the bundled-subprocess form). This is the simplest:
  install from the UI with nothing deployed. But the plugin runs as loomuxd's user, so whoever compromises loomuxd
  holds the token (§1.6).
- **B: only in a sidecar**: a container (or, on a bare host, a separate system user) running `--listen`, with the
  secret in a file only it reads (`token_secret_file`). loomuxd never sees it (§1.6, §1.8).
- **C (recommended): support both, and recommend B for production.** `token_secret` is optional when the file is
  present, as `kubeconfig` is in-cluster. The token can make and delete guests in the pool, and with
  `VM.GuestAgent.FileWrite` it can write any file as root in any of those guests. That is too much to share a uid
  with loomuxd's HTTP surface outside a test instance.

**9. Safety.**

- **Never touch what isn't its own: a rule, not an option.** The pool ACL, plus the three-part ownership check of
  9a.2 before every write, plus §1.9's orphan rule (this instance's marker, no row, older than 24 h).
- **Confirmation.** The host's existing ones apply unchanged: Delete lists the workspaces and says the data goes
  (§6), and from chat the router can only propose a new machine (§7), never stop or destroy one. Options:
  - **A (recommended): no more**;
  - **B: a soft delete** (`destroy` detaches the data disk and keeps it for N days), which costs storage and a
    sweeper.
- **The protection flag.** It "will disable the remove VM and remove disk operations" (`qm.conf`) and "prevent the
  CT or CT's disk remove/update operation" (`pct`).
  - **A (recommended): set it on persistent guests.** It stops a slip in the Proxmox UI. The plugin clears it itself
    before `destroy` and around `recreate`'s disk move, so it guards against people, not against the plugin.
  - **B: don't set it.**

  This matters more than on Kubernetes. A guest deleted in Proxmox takes its disks with it. So when a persistent
  machine's guest is gone from `targets.list`, the host's reconcile makes it again (`reconcileMissing`: "machine
  gone; making it again"), and it comes back from the template with the same name and host key but an **empty
  `/data`**. Nothing is left to restart it from. That meets the card's criterion ("persistent: restarted") only in
  letter. The protection flag makes such a delete take two deliberate steps in the Proxmox UI. Reporting it as
  `lost` instead would need the plugin to remember machines outside Proxmox, which it doesn't (9a.2).
- **Backups of persistent machines.**
  - **A (recommended): out of scope**, as §10 item 8 decided for the PVCs: git remotes are the backup. The README
    shows how to add the pool to a backup job for whoever wants one.
  - **B: the plugin manages backups.** That needs `VM.Backup` and backup storage, for working copies.

**10. Attach.** Proxmox's ways into a guest don't fit:

- `pct enter` and `qm terminal` need a root shell on the node;
- the console endpoints (`termproxy`, `vncproxy`) "require user privileges and cannot be accessed via an API token"
  (User Management, "API Tokens"), and they reach the guest's console, not the agent's tmux.

Options:

- **A (recommended): ssh only.** No `targets.attach_commands`, so attach-info offers the ssh form and a watch gets
  its read-only form (`tmux -L <socket> attach -r -t <session>`). The host already serves both for a plugin without
  the capability (`ReadOnlyAttachCommands` answers nil for it). A person needs a key the guest accepts. So the
  optional `attach_authorized_keys` (public keys) is appended to `authorized_keys` at create, with exactly §2.2's
  options, `no-port-forwarding,no-agent-forwarding,no-X11-forwarding`. That means no `command=` and no `no-pty`, so
  an interactive tmux attach works. These keys are for people trusted to drive. `-r` is what a watch's command asks
  tmux for, not an authorization: whoever holds such a key can run a writable attach. The same is true of a
  registered host today. A key that can only watch would need a forced command and is not offered in v1.
- **B: attach commands through the node** (`ssh root@node-a pct exec <vmid> -- …`). Rejected: it would hand people
  a root-on-the-node command.
- **C: wait for server-proxied attach** (`tui-client-design.md`, decision 5, later tickets). With it no plugin needs
  its own attach. A comes first and needs nothing removed later.

**11. Packaging.**

- **A (recommended): like Kubernetes and Docker.** Bundled in the server image (`Dockerfile` stage 1b), a signed
  release asset, and a sidecar image `ghcr.io/loomux/plugin-proxmox`, built by `plugins.yml`. One supply chain
  (§1.6), installable from the UI, a few MB of static Go.
- **B: sidecar image and release asset only.** A slimmer server image, but a bare-binary or single-container
  install needs a deployment change to use it.
- **C: its own repository, as a third-party plugin.** It would lose the bundled trust and the release cadence.

`template_version` isn't stamped at release, as `agent_image` is (§1.4). The operator builds the templates, so a
stamped version could name templates that don't exist yet.

**12. (new) How the bootstrap reaches a container.** A VM uses the guest agent (9a.3). A container has no guest
agent and no file-push endpoint.

- **A (recommended): the container's runtime environment.** `POST /nodes/{node}/lxc` takes `env` ("The container
  runtime environment as NUL-separated list", Proxmox VE 9.1). The plugin passes the host key and
  `authorized_keys` base64-encoded. On first boot the template's init, as root, writes them to
  `/etc/loomux/ssh-src` (root's, 0600; every boot copies them from there to `agent`'s files in `/run/loomux/ssh`,
  9a.3) and starts sshd as `agent`, which can't read init's environment.
  - *Removing it on every path, not only on success.* The plugin removes `env` (`PUT
    /nodes/{node}/lxc/{vmid}/config` with `delete=env`) from any guest of its own that still has it and has run for
    30 s (by its uptime), or that is stopped or failed. It checks on every `get`, `list` and `health`, so a crash
    or a failed call is retried at the next reconcile, not forgotten. Until the removal succeeds, the machine isn't
    `running`: it stays `starting` ("removing the bootstrap key from the container's configuration"), and after 5
    minutes it is `error` with that reason. Meanwhile `check` reports `bootstrap_secret_present` (a warning), naming
    the guest. A container whose `env` was removed before its first boot ever read it has no keys, so it is `error`,
    and Retry (`recreate`) bootstraps it again. `destroy` removes it with the guest.
  - The cost: until the removal, the key is in the guest's configuration under `/etc/pve`, readable by root on every
    node and through the API by anyone with `VM.Audit` on that guest. Compare §9's record volume on the Docker host's
    disk and §8's Secret in etcd.
  - **Feasibility comes first.** It needs 9.1 or later, and 9.1 introduced `env` with OCI containers, which Proxmox
    calls a technology preview. That `env` reaches a system container's init is not shown by the docs read here. So
    the implementation starts with a spike that proves it on a real 9.1, before any container code. If it fails,
    option C applies, and the container half waits for another route.
- **B: a one-time bootstrap login.** Create from the template with `ssh-public-keys` set to a one-off key, log in
  once, write the files, remove the key. Rejected: that first connection can't be pinned, which §2.2 exists to avoid.
- **C: VMs only in v1.** Containers follow once a route is proven. This trims decision 1 rather than overriding it,
  so it is the owner's call, and it is A's fallback either way. Until the spike passes, 9a.4's container column is
  the design, not a promise.

### 9a.6 Security, beyond §4

| Asset / threat | Mitigation |
|---|---|
| The API token | privilege-separated, confined to the pool, the storages, one network and node read access (question 4); `x-secret` or sidecar-only (question 8); scrubbed from plugin output like every plugin secret (§4) |
| `VM.GuestAgent.FileWrite` (write any file as root in the pool's VMs) | needed for the VM bootstrap; confined to the pool by the ACL; stated in the manifest's permissions so the install screen shows it |
| A reused VMID, or a marker or tags edited by a person | the three-part ownership check (pool, name, marker) before every write (9a.2); a guest that fails it is never changed |
| The host private key at rest | on the guest's root disk (both kinds). For a container, also in its Proxmox configuration until the plugin removes it, retried on every reconcile and reported by `check` while it lasts (question 12) |
| An agent escaping an unprivileged container | containers share the node's kernel, behind user namespaces; no `nesting`, `keyctl` or `fuse` features, no bind mounts (`non-volume mount points … are restricted to root@pam` anyway). For untrusted work, choose a VM size: that is decision 1's point |
| An agent reaching the LAN | no egress policy in v1; a dedicated VLAN or VNet with the network's firewall, said at install (question 7) |
| The templates | built from the pinned agent image (container) or its Dockerfile's steps (VM); the token can use them but not change them (question 4) |

### 9a.7 Tests

- **Unit tests against a fake Proxmox API**: an in-memory server with clone, create, tasks, `cluster/resources`,
  the guest agent, move disk and delete. It reuses VMIDs and enforces the permissions the schema lists, so a
  privilege missing from the role fails a test.
- **`plugintest.Run` and `RunTargets`** against the fake.
- **An opt-in end-to-end test** (`-tags proxmox`) against a real Proxmox VE, run by hand, once for a VM size and
  once for a container size. It goes through create, `running`, the target probe, a dispatched task completed, then
  stop and start (keeping `/data`, the address and the pin), recreate onto a new template version (`/data` and the
  host key kept, a new VMID and address, which the host re-pins with the same key), and destroy (the guest and its
  disks gone). Plus a guest deleted by hand (persistent: made again, with an empty `/data`, question 9; ephemeral:
  lost), an orphan with this instance's marker destroyed after 24 h while an unmarked guest in the pool is left
  alone, a crash injected after each step of create (the retry completes it) and of recreate (`error`, then Retry
  completes it), and two creates at once getting different VMIDs and addresses.
- **`check`'s problems**, each pinned by a test: a missing privilege by path, an unreachable API, a wrong CA or
  fingerprint, a Proxmox VE too old, a template missing or at another version.

### 9a.8 What approving means

Approving the recommendations means:

- **4:** a least-privilege custom role on the pool, and `tls_ca` (the cluster CA, or empty for public certificates)
  as the only TLS trust. Fingerprint pinning comes in only if the owner picks "both" instead.
- **5:** every guest is a target.
- **7:** static addresses from a range reserved for the instance, on a VLAN or VNet reserved for agent machines, no
  egress policy.
- **8:** the token in the config or a sidecar, with the sidecar recommended for production.
- **9:** the host's existing confirmations, the protection flag on persistent guests, no backups by the plugin.
- **10:** ssh-only attach with optional attach keys.
- **11:** bundled like the other two plugins.
- **12:** the container bootstrap through `env`, proven by a spike before any container code, with "VMs first" as
  the fallback.

Then implementation follows §11's pattern: one PR for `plugins/proxmox` with the fake API and the conformance
suite, the template recipes in its README, `docs/deploy/plugins.md`, and a changelog fragment.

## 10. What the cluster would need (handoff to the orchestration workspace; nothing edited here)

For the TEST instance (`services/base/loomux`), mirrored later for `loomux-prod` with its own namespace. The
recommended form is the **sidecar**: loomuxd's container never holds a Kubernetes credential.

1. **Namespace** `loomux-agents`, labelled `pod-security.kubernetes.io/enforce: restricted` (and
   `warn`/`audit` the same), `app.kubernetes.io/part-of: loomux`.
2. **ServiceAccount** `loomux-plugin-kubernetes` in `loomux`, set as the loomuxd pod's `serviceAccountName`
   with `automountServiceAccountToken: false` on the pod; its token is a `projected` volume
   (`serviceAccountToken`, `expirationSeconds: 3600`) **mounted only into the plugin container**. A **Role**
   in `loomux-agents` with the verbs of §8 (`networkpolicies list` included, LOOM-201) and a **RoleBinding**
   to it. No ClusterRole, no `pods/exec`,
   nothing in `loomux` itself.
3. **The plugin sidecar** in the loomuxd Deployment: container `plugin-kubernetes`, image
   `ghcr.io/loomux/plugin-kubernetes@sha256:…` (pinned like the server image), args
   `["--listen", "/run/loomux/plugins/kubernetes.sock"]`, `runAsUser: 10003`, `runAsGroup: 10001` (so the
   socket it creates at mode 0660 is connectable by loomuxd's uid 10001 through the pod's `fsGroup`),
   read-only root, all capabilities dropped, no privilege escalation, small requests/limits; an `emptyDir`
   `plugins-sock` mounted at `/run/loomux/plugins` in **both** containers; the token projection mounted in
   this container only. loomuxd gets `LOOMUX_PLUGIN_SOCKET_DIR=/run/loomux/plugins` (the image's default).
   The plugin's configuration (namespace, storage class, image, sizes, `require_network_policy`) is entered
   in the UI and stored in the database, not in the manifests (open question 19 offers a GitOps seed).
4. **Headless Service** `loomux-agents` in `loomux-agents`: `clusterIP: None`, selector
   `loomux.io/role: agent`, port 2222; `publishNotReadyAddresses: true` so the name resolves while sshd starts.
5. **A policy engine**, because NetworkPolicy is not enforced today (Flannel v0.27.4, no controller, proven
   with a deny-all test). The cluster's first choice, **kube-network-policies** (a policy-only nftables
   DaemonSet, the smallest change), is the one this design recommends; Calico policy-only on Flannel
   (Canal) or kube-router firewall-only would do the same; a Cilium migration is not worth it for this. Until
   one is installed, the plugin reports `network_policy_not_enforced`, offers no egress choice, and TEST runs
   with `require_network_policy: false` and the warning in view; **prod sets it `true`**.
6. **NetworkPolicies** in `loomux-agents`, which do nothing until item 5 and everything after it:
   (a) default deny ingress and egress for `loomux.io/role=agent`;
   (b) allow ingress to TCP 2222 from `namespaceSelector: {kubernetes.io/metadata.name: loomux}` +
   `podSelector: {app: loomuxd}`;
   (c) an explicit egress rule to kube-dns: `namespaceSelector: {kubernetes.io/metadata.name: kube-system}`
   + `podSelector: {k8s-app: kube-dns}`, UDP and TCP 53;
   (d) for `loomux.io/egress=internet` pods, allow egress to `0.0.0.0/0` **except** `10.0.0.0/8` (covers the
   pod CIDR `10.244.0.0/16` and the service CIDR `10.96.0.0/12`, listed anyway for readability),
   `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10` (the Tailscale CGNAT range), `169.254.0.0/16`,
   `127.0.0.0/8`; `none` pods match only (a)–(c). The plugin reads these (§8, LOOM-201): any other policy
   that may select a `none` pod and allows it more than (c) withdraws `none`, so additions for agents select
   `loomux.io/egress=internet`;
   (e) for `loomux.io/egress=trusted` pods (LOOM-226, §8; only the machines the plugin's `trusted_machines`
   names), allow egress to `0.0.0.0/0` **except** the pod CIDR `10.244.0.0/16`, the service CIDR
   `10.96.0.0/12`, `169.254.0.0/16` and `127.0.0.0/8`: the internet, the LAN (`192.168.0.0/16` with the VIP
   and the hosts, and the nodes) and the tailnet's `100.64.0.0/10`. `deploy/test/kind/30-networkpolicies.yaml`
   has it as `agents-allow-trusted`. Without it a trusted machine reaches kube-dns only.
7. **ResourceQuota** `loomux-agents` (TEST, to tune): `requests.cpu: 4`, `limits.cpu: 8`,
   `requests.memory: 8Gi`, `limits.memory: 16Gi`, `pods: 10`, `persistentvolumeclaims: 6`,
   `ceph-rbd-sc.storageclass.storage.k8s.io/requests.storage: 100Gi`; a **LimitRange** with the `small`
   defaults so a pod never runs unbounded. `pods` includes the canaries (LOOM-208, §8): up to one per node being
   checked plus the check's own, for each plugin configuration whose canaries are still live, so at least
   `max_environments` + 2 × (nodes + 1) for a restart or rollout, plus (nodes + 1) per further restart within
   4 minutes. 10 is 5 + 2 × (1 + 1) = 9 for one node, and a spare; recompute it for the cluster's node count.
   With sizes that request less than their limits (LOOM-241, §8), the machines' requests count against
   `requests.*` and their limits against `limits.*`: a cc machine of 1.5 GiB request / 4 GiB limit takes
   1.5Gi of `requests.memory` and 4Gi of `limits.memory`, so size `limits.memory` for the sum of the limits
   (the overcommit the quota allows), not only `requests.memory`.
8. **PBS backup**: `lx-*-data` PVCs are the user's working copies of repositories, not system state; recommend
   **not** adding them to the nightly PBS set in v1 (git remotes are the backup), stated in the handoff so it
   is a decision, not an omission.
9. **Prod**: nothing until TEST has run the plugin for a while; then `loomux-prod-agents` with the same shape,
   `require_network_policy: true`, and the policy engine in place first.

## 11. Phased PR plan

| PR | Scope | Depends on |
|---|---|---|
| **1. Plugin framework** (host side, LOOM-178 implementation part 1) | `plugins/`: manifest parsing and validation, the catalog over the three sources, the JSON-RPC client with `Content-Length` framing and per-call deadlines, the subprocess supervisor and the socket connector, `plugins` + `settings` tables (migration `00028_plugins`) with encrypted config, the plugin lifecycle API of §5 (install, configure, enable/disable, upgrade, check, uninstall; `targets=destroy|keep` is accepted and validated from PR 1, and never blocks until PR 2 gives a plugin machines to own), trust (bundled / attestation-verified via the LOOM-118 verifier / unsigned), `plugintest` (a conformance suite any plugin binary must pass) and `loomux-plugin-fake` (a test plugin), deep-health component, metrics, docs (`docs/deploy/plugins.md`), `core-design.md` §1/§7 paragraph | LOOM-138 (merged) |
| **2. Target-provider capability** (part 2) | `providers/`: the Manager, `00029_environments`, the `targets.*` client, target API additions of §5, cascade delete, vault `target_id` scope, attach-info `attach_commands`, router snapshot fields and the start-if-stopped dispatch stage; the fake plugin grows an in-memory `targets.*` | PR 1 |
| **3. Agent image and the plugins workflow** | `deploy/agent/{Dockerfile,entrypoint.sh,sshd_config}`; `plugins.yml` builds the agent image, every plugin binary and image, signs them (GitHub attestations), publishes `ghcr.io/loomux/agent` and `ghcr.io/loomux/plugin-*`; the server `Dockerfile` gains a stage that builds the plugin modules and bundles their binaries; `docs/deploy/agent-image.md`. (LOOM-194 later moved the publishing into the release run, `image.yml` calling `agent.yml` and `plugins.yml`, so every image carries the server's version.) | none (can run beside PR 1) |
| **4. Kubernetes plugin** (LOOM-179) | `plugins/kubernetes` module, client-go, objects, pod spec, the enforcement check, `--listen` form; a `kind`-based CI job; the §10 handoff | PR 1, 2, 3 |
| **5. Docker plugin** (LOOM-180) | `plugins/docker` module: ssh dial-stdio and socket transports, objects, archive upload, host-key scan-and-pin; CI against the runner's docker | PR 1, 2, 3 |
| **6. Web** (loomux/web) | Plugins page, the Machines page with its two Add flows, created-machine cards, warnings, attach commands, update badge | PR 1, 2 (fake plugin for dev) |
| **7. Deploy** | Cluster changes landed by the orchestration workspace (sidecar, policy engine); TEST installs the plugin from the UI, creates its first machine, a dispatch round-trip; then the user decides about prod | PR 4, §10 |
| later | `provision_target` routing action; per-workspace machines; a sandboxed runtime class; registry fetch at install; VM/VPS plugins (Proxmox, designed in §9a; libvirt, a cloud provider) against the same protocol | use |

PR 1 ships with no capability but `plugin.*` and changes nothing for a deployment that installs no plugin;
PR 2 is where the target API additions land. Each plugin module has its own `go.mod` with a `replace` to the
root (no `go.work` is committed: the root's tooling stays in module mode), and CI runs `go test` per module
(`plugins.yml`).

## 12. Test strategy

- **Plugin conformance (`plugins/plugintest`).** The analogue of `storetest`/`executortest`: given a way to
  launch a plugin (a binary, or an in-process fake), the suite drives `describe` (manifest well-formed, matches
  disk), `configure` with valid and invalid config, `check`, then the `targets.*` lifecycle: create twice
  with the same id (idempotent), get, list filtered by instance, stop/start (if declared), recreate, destroy
  twice, health, attach commands within the grammar; and protocol conformance: unknown method → error, a
  malformed frame, a frame over 1 MiB (refused), a slow call hitting its deadline. The fake plugin passes it
  in unit tests; the real plugins pass it in their integration jobs.
- **Host framework, in-process.** Catalog over temp dirs and a socket; supervisor: crash → restart with
  backoff → `error` after three; hang → deadline; `shutdown` → kill after 10 s; a clean environment (no
  `LOOMUX_*` reaches the child, asserted by the fake echoing its env); install/configure/disable/upgrade/
  uninstall state machine; secrets encrypted with AAD, never in any response (the LOOM-139 JSON scan on every
  plugin route), a manifest that differs from `describe` refused; attestation verification with the LOOM-118
  fixtures; `targets=keep` leaves working targets; `targets=destroy` cascades.
- **Manager, in-process** (against the fake plugin with scriptable failures: create fails at step 2, the
  machine vanishes, the image pull hangs): the state machine, the reconcile table, the orphan TTL, the
  resume-after-crash of `creating` rows, the start-if-stopped dispatch stage; API contract additions via
  `TestAPIv1Contract -update`; negative tests: plugin fields on a registered host, connection fields on a
  created machine, sizes not offered, `stop` of an ephemeral machine, `pin`/`migrate-ssh` on a created
  machine, a second instance's objects never listed, a plugin's address outside the host grammar refused.
- **Kubernetes plugin.** (a) Unit tests with client-go's fake clientset, asserting every security field of the
  pod spec, the labels, the canary's exit-code handling. (b) An **integration job in CI** (`k8s-integration`,
  separate from `test`, required for plugin PRs): `helm/kind-action` brings up kind, the job builds the agent
  image and `kind load`s it, applies the §10 manifests (a test copy under `deploy/test/kind/`), runs the
  conformance suite against the plugin binary with a kubeconfig, then a `//go:build k8sintegration` host test
  creates a machine end to end: environment `running`, port-forward 2222, connect through the real
  managed-mode `RemoteExecutor` (AgentPool, pinned host key with the forwarded `[127.0.0.1]:port` host), run
  `tmux -V` and the `test` steps, `stop`/`start`/`destroy`, assert nothing is left. kind's default CNI enforces NetworkPolicy, so the job sets `LOOMUX_KIND_ENFORCED=1`
  and asserts the check reports `enforced` (without it, the test expects `not enforced`, for a cluster with no
  engine). CI read kind as not enforced until 2026-10-13: the canary probed before the engine had learned its
  address, the start-up gap §8's retries now cover. Every exit code is also pinned by unit tests.
- **Docker plugin.** Unit tests against an in-memory Engine API (with Docker's port reallocation, archive
  refusal, anonymous volumes and label filters); an integration test on the GitHub runner's own docker over
  the unix socket (the conformance suite; then create, ssh in at the published port on `127.0.0.1` with the
  host key pinned, tmux, stop and start at the same port, recreate at the same port, destroy leaving nothing),
  and the same through SSH to the runner itself (`targets/sshtest`, whose shell runs the real `docker system
  dial-stdio`). The ssh dial-stdio transport's unit tests use `sshtest`'s `Exec` hook piping to the fake
  engine. The first real run against host-a by hand is pending the user's go.
- **Agent image.** The workflow builds it, runs `claude --version`, `codex --version`, `opencode --version`
  (above the floors), `tmux -V`, `sshd -t`, checks the user is 10002 and `/` is read-only, generates a key,
  starts the container with it and logs in over ssh, runs the folder-trust Python script once, runs the
  canary command, and scans with trivy (fail on critical).
- **Security tests** (the LOOM-139 pattern): the pod spec and the container flags carry no `LOOMUX_*`, no
  token automount, no socket mount; a JSON-response scan for the host private key, the managed private key
  and every `x-secret` value on every plugin and target route; logs captured for key material and config
  secrets; label values from user text never reach object names; the subprocess's environment.
- **On TEST**: install the plugin from the UI (sidecar form), see the `not enforced` warning, create a small
  machine, provision a workspace by chat, run a Claude Code turn with a target-scoped token, stop/start,
  update after an image bump, uninstall with `keep` and reinstall, destroy; all four `test` steps green at
  each stage.

## 13. Open questions, each with a recommendation

1. **Plugin boundary** — out-of-process plugins from v1, first-party ones bundled in the image and also
   shipped as sidecar images *(recommended)* vs compiled-in behind an enable switch. §1.2.
2. **Protocol** — JSON-RPC 2.0 with `Content-Length` framing over stdio / a unix socket *(recommended)* vs
   gRPC (hashicorp `go-plugin`). §1.3.
3. **Distribution** — bundled binaries + signed release assets + plugin container images; no registry fetch
   at install in v1 *(recommended)* vs download-at-install now. §1.2.
4. **Trust** — bundled trusted as the image; non-bundled first-party verified by attestation; third-party
   needs an explicit confirmation that names its isolation (none as a subprocess, its own container as a
   sidecar) *(recommended)*. §1.6.
5. **Uninstall with targets** — refuse unless the user chooses destroy or keep *(recommended)* vs always
   destroy. §1.5.
6. **Transport** — sshd in the machine behind the managed-mode executor *(recommended)* vs a Kubernetes/
   Docker exec executor through the plugin. §2.1.
7. **Machine granularity** — one machine per target, workspaces as directories on it *(recommended)* vs one
   per workspace. §2.4.
8. **Namespace** — a separate `loomux-agents` namespace per instance, PSA `restricted` *(recommended)* vs
   agents in `loomux` itself (simpler RBAC, no isolation from loomuxd's secrets: rejected).
9. **Pod controller** — bare Pods reconciled by the host *(recommended)* vs a one-replica StatefulSet per
   machine.
10. **Agent image base and contents** — Debian slim + Node 22, the three CLIs pinned, python3, git, ripgrep,
    no compilers *(recommended; a `-full` variant with build tools can follow if agents keep asking)*. §3.
11. **Agent auth** — vault with a new `target_id` scope, plus a persistent home for a one-time interactive
    sign-in *(recommended both)* vs only one of them. §3.
12. **Egress and the policy engine** — internet allowed, cluster, RFC 1918, CGNAT, link-local and loopback
    denied once a policy engine exists; until then the plugin tests enforcement, warns, withdraws the egress
    choice and `require_network_policy` (default `false`, `true` for prod) decides whether machines may be
    made at all; the cluster installs kube-network-policies *(recommended)* vs refusing to create any
    machine on an unenforced cluster (safe, but TEST couldn't exercise the plugin while the engine is
    decided), or ignoring enforcement (rejected). §4, §8, §10.
13. **Docker credentials and transport** — the plugin's own SSH key and pinned host key, the Engine API over
    `docker system dial-stdio` *(recommended)* vs a TLS TCP endpoint with client certs, or sharing loomuxd's
    managed key (rejected: the plugin must not reach the host's keys). §9.
14. **Sandboxed runtime** — not in v1 *(recommended)*; a `runtime_class` plugin setting is a one-line
    addition when the cluster has gVisor or Kata.
15. **Router creating machines** — not in v1 *(recommended)*; `provision_target` behind a confirmation later.
    §7.
16. **Deleting a created machine** — cascade (workspaces, tasks, credentials, data) in one `DELETE`
    *(recommended)* vs keeping the rows and marking the machine destroyed (two steps, history kept). §5.
17. **PVC backups** — not in the nightly PBS set *(recommended)*; git remotes are the backup. §10.
18. **Kubernetes client in the plugin** — `client-go` *(recommended, a change from revision 1: the plugin is
    its own module, so its dependency weight no longer lands in the server)* vs a hand-written REST client.
    §8.
19. **Plugin configuration source** — the database, through the UI and API *(recommended)*, with an optional
    `LOOMUX_PLUGINS_SEED` JSON (applied once when the database has no such instance) for GitOps-style
    deployments as a follow-up if wanted, vs environment-only configuration (no UI). §1.5, §10.
    *Implemented in LOOM-219, refined:* the seed installs what is missing and also reconfigures the
    instances it made (their ids in the `plugins_seed_owned` setting), never one made through the UI or API;
    secrets only as `{env}`/`{file}` references; an instance it no longer lists is kept unless `prune`, and
    even then not while it owns machines; a malformed seed stops startup, an entry that fails to apply is
    logged and retried for a while. `docs/deploy/plugins.md` has the format.
    *Extended in LOOM-236:* an optional `machines` list declares persistent machines by target name: made when
    missing (their target ids in `machines_seed_owned`), their target options kept as the seed says, a change
    that needs a recreate or a new machine only logged, and never destroyed, `prune` or not.

## 14. Decisions for the user

Approving this revision with the recommendations above means: out-of-process plugins over JSON-RPC, bundled
in the image and offered as sidecar images, with no registry fetch yet (1–3); the trust model of §1.6 (4);
explicit destroy-or-keep on uninstall (5); sshd in the machine on the managed executor (6); machine per
target with one `/data` volume (7); a separate PSA-restricted namespace and bare pods (8, 9); the image as in
§3 (10); vault target scope plus persistent home (11); enforcement-tested egress with
`require_network_policy` and kube-network-policies on the cluster (12); the Docker plugin's own SSH key over
dial-stdio (13); no sandbox runtime, no router-made machines (14, 15); cascading delete (16); no PVC backups
(17); client-go in the plugin (18); plugin configuration in the database (19). Anything decided differently is
changed here before PR 1 starts, and the change is sent back to the orchestration workspace as a handoff.

The Proxmox VE plugin's questions are decided separately, in §9a.5 and §9a.8 (LOOM-329).
