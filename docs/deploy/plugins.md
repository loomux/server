# Plugins (LOOM-178)

A plugin extends Loomux with something that needs infrastructure
credentials and infrastructure-specific code: the first kind creates
machines for agents on demand (a Kubernetes pod or a Docker container
per target). Plugins are opt-in per deployment, installed from the web
UI or `POST /api/v1/plugins`. Without one, Loomux works exactly as before:
you register the hosts you already use. Design and threat model:
`docs/design/target-providers.md`.

## Where loomuxd looks

| Setting | Image default | What is there |
|---|---|---|
| `LOOMUX_PLUGIN_BUNDLE_DIR` | `/usr/local/lib/loomux/plugins` | first-party plugins shipped in the image, one directory each with `plugin.json` and `loomux-plugin-<name>`. Trusted as the image is. The Kubernetes plugin (`plugins/kubernetes/README.md`) and the Docker plugin (`plugins/docker/README.md`) are bundled. |
| `LOOMUX_PLUGIN_DIR` | `plugins/` beside the database | plugins you put there yourself, same layout. Installed, upgraded to and started only when verified (below) |
| `LOOMUX_PLUGIN_SOCKET_DIR` | `/run/loomux/plugins` | sockets served by sidecar containers (`loomux-plugin-<name> --listen /run/loomux/plugins/<name>.sock`). The recommended form on Kubernetes: the plugin container alone holds the cluster credential |

`GET /api/v1/plugins/available` is the catalog of all three.

## Verifying plugins from the plugin directory (LOOM-218)

A plugin from `LOOMUX_PLUGIN_DIR` runs as loomuxd's own user, so
loomuxd runs only one whose executable something vouches for:

- **a pinned digest:** its sha256 is in `LOOMUX_PLUGIN_DIGESTS`
  (`sha256:<hex>`, separated by commas or spaces): a build you vetted
  yourself. Shown as `pinned:sha256:<hex>`.
- **a signed build:** a Sigstore bundle beside the executable,
  `loomux-plugin-<name>.sigstore.json`, holding SLSA v1 build provenance
  over the executable's sha256, signed by a GitHub Actions workflow
  listed in `LOOMUX_PLUGIN_SIGNERS` (its full URI, for example
  `https://github.com/acme/loomux-plugin/.github/workflows/release.yml@refs/heads/main`).
  That's what `actions/attest-build-provenance` makes for a binary, and
  `gh attestation download` fetches. Shown as `signed:<workflow>`. It
  is checked against Sigstore's trust root: `LOOMUX_PLUGIN_TRUSTED_ROOT`
  names a `trusted_root.json` to use (pinned, or for a server without
  internet), else Sigstore's public-good root comes from its TUF
  repository, every update authenticated against the root
  sigstore-go embeds, cached beside the database, and fetched only when a
  bundle has to be checked. The manifest needs no signature of its own:
  loomuxd refuses a plugin whose manifest differs from the one its
  (verified) executable describes.

An unverified plugin is still listed by `GET /api/v1/plugins/available`
(`trust: "unsigned"`), but its install or upgrade answers `422` with why
(no bundle and no pinned digest, a bundle for another binary, a signer
not trusted, …). An installed plugin whose executable no longer
verifies (replaced since a verified install) is refused at start, status
`error`; its machines keep working as ordinary targets. One installed
unverified before this check (or with the opt-out) still starts, with a
warning in the log.

`LOOMUX_PLUGIN_ALLOW_UNSIGNED=true` turns the requirement off, for local
development: unverified plugins are installed and started, each with a
warning, and loomuxd logs at startup that the check is off.

Bundled plugins are trusted as the image is, and sidecars aren't checked
here: loomuxd sees only their socket, so the image they run is the
deployment's to pin by digest (and verify with the cluster's admission
policy, if it has one). First-party plugins are bundled; their
release-asset binaries aren't published or attested yet, so for now a
first-party plugin from the plugin directory is verified by pinning its
digest.

## What a plugin runs as

A plugin from a directory runs as a **subprocess of loomuxd, as
loomuxd's own user**, with a clean environment (`PATH`, `HOME`,
`TMPDIR`, the locale; never `LOOMUX_*`). That isolates crashes and
dependencies, not secrets: a same-user process can read loomuxd's
database and environment. For a plugin you don't fully trust, run it as
a sidecar instead.

A sidecar plugin runs in its own container with its own user and
mounts; loomuxd only reaches its socket. On Kubernetes, give the pod the
plugin's ServiceAccount with `automountServiceAccountToken: false` and
project the token into the plugin container only.

## Installing and configuring

Install needs `LOOMUX_MASTER_KEY`: secret settings (`x-secret` fields
of the manifest's schema) are encrypted with it, like the vault and the
managed SSH keys, and never returned by the API. The install dialog
shows the plugin's permissions, its trust and its isolation first.

A plugin that starts but can't work (its check fails) stays installed
in status `error` with the reason, so you can fix its configuration;
`PUT /api/v1/plugins/{id}/config` reconfigures it in place. **Disable**
stops it and keeps everything; its machines keep working as ordinary
targets, only their start/stop/recreate/destroy pause. **Uninstall**
asks what to do with its machines: destroy them (data included) or keep
them as plain hosts.

## Declaring plugins in the deployment (`LOOMUX_PLUGINS_SEED`)

For a GitOps deployment, the plugin instances can be declared instead
of installed by hand (LOOM-219). `LOOMUX_PLUGINS_SEED` holds the JSON,
or the path of a file with it (a mounted ConfigMap):

```json
{
  "prune": false,
  "plugins": [
    {
      "label": "cluster-a",
      "plugin": "kubernetes",
      "source": "socket",
      "config": {"namespace": "loomux-agents", "storage_class": "ceph-rbd-sc-delete"},
      "secrets": {"kubeconfig": {"file": "/run/secrets/loomux-plugin/kubeconfig"}}
    }
  ],
  "machines": [
    {"name": "cc", "plugin": "cluster-a", "size": "large", "persistent": true, "egress": "internet",
     "require_confirmation": true, "relay": "last_message", "keep_idle_sessions": true}
  ]
}
```

`plugin` and `source` (`bundled`, `dir` or `socket`) are what the
catalog lists; `config` is the configuration as the install form takes
it, without its secret fields. Those are never written in the seed: each
is a reference in `secrets`, to an environment variable (`{"env":
"NAME"}`) or a file (`{"file": "/path"}`, its trailing newline dropped),
read when the seed is applied. A secret field in `config` is refused.

After the installed plugins have started, loomuxd logs the plan on one
line (`plugins seed plan`) and applies it:

- an instance the seed lists and none exists with that label is
  installed, as `POST /api/v1/plugins` would;
- one the seed installed is reconfigured when the seed says otherwise
  (a secret's new value counts; a secret dropped from the seed is
  cleared), and left alone when nothing changed;
- one installed through the UI or API is never touched, even with a
  label the seed lists: the log says so. Which instances are the seed's
  is kept in the database (the `plugins_seed_owned` setting, their ids);
- one the seed installed and no longer lists is kept, unless the seed
  says `"prune": true`: it is then uninstalled, but only if it owns no
  machines. Destroying machines is never the seed's to do: uninstall
  such an instance through the API, choosing to destroy or keep them.

The seed is the source of truth for its own instances: a change made to
one through the UI is undone at the next start if the seed differs.

A malformed seed (not JSON, an unknown field, a label twice, a secret
both inline and referenced) stops loomuxd at startup, like any malformed
setting, before anything is applied. A problem only applying reveals (a
plugin not in the catalog yet, a missing environment variable or file, a
check that fails) is logged per instance and loomuxd runs on; an entry
whose plugin isn't there yet (a sidecar still starting) is tried again
every 30 s for 10 minutes. `LOOMUX_PLUGINS_SEED_DRY_RUN=true` logs the
plan and applies nothing.

### Machines in the seed (LOOM-236)

`machines` (optional) declares persistent machines, the way `POST
/api/v1/targets` with a `plugin` object makes one. Each entry has:

- `name` (the target's name, which the seed matches it by) and `plugin`
  (the label of the plugin instance that makes it: one from `plugins` or
  one installed by hand);
- the machine's shape: `size`, `persistent` and `egress`, each the
  plugin's default when left out. Give `persistent: true` explicitly
  for a machine that must keep its data;
- the target options a machine takes: `permission_mode`, `purpose`,
  `allowed_agent_types`, `allow_provision`, `allow_shell`,
  `require_confirmation`, `relay` and `keep_idle_sessions` (LOOM-227: the
  idle reaper leaves its sessions open, as a hub's must be), spelled as
  in the API.

A field left out says nothing: the default when the machine is made, and
after that whatever the machine has (a change made through the API
stands).

After the plugin instances, loomuxd logs a second plan line
(`machines seed plan`) and applies it:

- a machine the seed lists and no target has that name is created, and
  recorded as the seed's (the `machines_seed_owned` setting, their target
  ids). A machine whose instance isn't installed or running yet is tried
  again with the instances (every 30 s for 10 minutes);
- on a machine the seed made, the target options are kept as the seed
  says: they change without touching the machine, like `PUT
  /api/v1/targets/{id}`;
- what would need the machine made again is **logged as a warning and not
  done**: a new `size` needs a recreate (`POST
  /api/v1/targets/{id}/recreate {"size": …}`, which restarts it); a
  different `persistent` or `egress`, or another plugin instance, needs
  a new machine. The log line says how;
- a target with that name made through the UI or API is left alone;
- **a seed never destroys a machine**, `prune` or not: one it made and no
  longer lists is kept (and is the seed's again if listed again). Delete
  it through the API. A seeded machine deleted through the API and still
  in the seed is made again, empty, at the next start; take it out of
  the seed first to remove it for good;
- don't rename a seeded machine through the API: the seed matches by
  name, so it would make another one and keep the renamed one.

A malformed machine entry (an unknown field, no name, a name twice, an
invalid label, permission mode, purpose or relay) stops loomuxd at
startup like the rest of the seed. A dry run plans the machines too; one
whose instance is only in the seed's plan shows as `create (after its
plugin instance …)`.

## Upgrades and compatibility

A bundled plugin's available version changes with the image; a
directory plugin's when you replace its files; a sidecar's with its
container. `GET /api/v1/plugins` shows `version` next to
`available_version`; `POST /api/v1/plugins/{id}/upgrade` starts the new
version beside the old one and checks it before switching: if it can't
start or fails its check, the old version keeps running and the row
keeps its version (`422` with the reason). It is refused up front if
the new version drops a capability the plugin's machines rely on.

**Bundled and sidecar plugins follow their image without an upgrade.**
First-party plugins are built with the server and carry its version
(`docs/release/versioning.md`, "Images"), so every server release
bundles a new plugin version, and a sidecar's version changes with its
container. At startup the server adopts the new version on its own,
for a bundled plugin and for a sidecar (from what it describes itself
as), when it declares the same capabilities and configuration schema
as the installed one, defaults aside: the row moves to the new
version and the new binary runs, nothing to click. A setting still
equal to the plugin's previous default follows its new default at that
point (the `agent_image` pin of a release, for instance); one that
differs from the previous default stays. The server can't tell a value
you set from the default it equals, so to freeze an image, pin a value
other than the one the plugin shipped with. A sidecar that isn't up
yet when the server starts (no socket, or nothing listening on it) is
waited for (#465): the plugin shows `restarting`, "waiting for the
sidecar's socket", and the start is retried with backoff (1 s, doubling
to 30 s) for 10 minutes, adopting the new version the same way once the
sidecar answers. After that it is in status `error`; enabling it again
waits another 10 minutes. An install finds only a sidecar that
answers, but one that goes away between being listed and being started
is waited for the same way: the install returns with the plugin
`installing`, not an error. A socket that answers but fails the
handshake fails at once. When the capabilities or
the schema's shape changed, the plugin stays stopped in status `error`
with a reason naming the new version ("upgrade the plugin"): the old
binary is no longer there, and only `POST /api/v1/plugins/{id}/upgrade`,
which applies the same default rule, adds new settings' defaults and
checks the new version, can move it. A directory plugin is yours to
upgrade: replace its files, then press Upgrade.

**`min_host_version` is enforced.** A manifest's `min_host_version` is
checked against the server's version. The server **refuses** a plugin
when it is below that minimum (`0.3.81` or `0.4.0` on a `0.3.80`
server) or on another major (from 1.0 the major is the compatibility
unit; a `1.x` plugin on a `2.x` server, or a `0.y` one on a `1.x`
server): `GET /api/v1/plugins/available` still lists it, with
`incompatible` saying why; installing or upgrading to it answers `409`,
and an installed one stays stopped in status `error` with the same
reason. A plugin built for an **older `0.Y`** than the server's
(`min_host_version 0.3.0` on a `0.4.2` server) is listed with
`incompatible_warning` instead and a warning is logged, but it installs
and runs: under 0.x the minor is where things change, so it may not
match, and the message says so. A server built without a release version
(`dev`, a plain commit build) runs anything. Bundled plugins always
match, since they are stamped with the server's own version; the rule
matters for a sidecar or a directory plugin from another release.

Whatever a plugin writes (its stderr, an error message, a check
problem) is scrubbed of the plugin's own secret settings before Loomux
stores, shows or logs it.

## Machines a plugin makes

A plugin that declares `targets.create` offers **Create a machine** on
the Machines page (and `POST /api/v1/targets` with a `plugin` object).
Loomux generates the target's SSH key and the machine's host key, pins
the host key before the machine exists, and registers the machine as an
ordinary managed remote target (user `agent`, workspace root
`/data/work`). The machine comes up in the background; the target shows
`plugin.status` (`creating`, `starting`, `running`, `stopped`, `error`,
`lost`, `detached`) next to the usual health. Stop keeps a persistent
machine's data and frees its compute; start brings it back at the same
address; recreate applies the plugin's configured image; deleting the
target destroys the machine, its data, its workspaces and the
credentials scoped to it. A dispatch to a stopped machine starts it
first. With `LOOMUX_MACHINE_IDLE_STOP` set (for example `4h`; off by
default), a persistent machine nobody has used for that long is stopped
at the next reconcile, its reason saying so, and the next request to it
starts it again (LOOM-217): idle means no task there unfinished (running,
waiting for input or for you, taken over) and nothing dispatched to it
since. Its data is kept; tmux sessions on it end with the stop. An
ephemeral machine is never stopped this way. Loomux reconciles with the plugin on the probe interval: a
machine left creating by a restart is resumed, a persistent one the
plugin lost is made again, an ephemeral one is marked lost and its
workspaces archived, and machines the plugin has that Loomux doesn't
know are destroyed after a day.

A Kubernetes machine's egress is `internet` unless you ask for another:
`none` (kube-dns only, offered while the plugin proves the cluster
confines it) or `trusted` (the LAN and the tailnet as well, LOOM-226).
`trusted` is for the machines you name in the plugin's
`trusted_machines`, and needs the cluster's NetworkPolicy for
`loomux.io/egress=trusted` (design §10 item 6 (e); the plugin's README
says exactly what it opens). Loomux never picks it for you and logs
every machine made with it.

A Kubernetes size can request less than its limits (LOOM-241):
`{"cc": {"cpu": "2", "memory": "4Gi", "disk": "40Gi", "memory_request": "1536Mi"}}`
is placed on a node with 1.5 GiB of memory free to request and may use
4 GiB. Under memory pressure on its node such a machine is among the
first evicted, losing its tmux sessions (a persistent one keeps its
volume); the quota counts its request and its limit separately. Without
the request fields a size requests what it limits, as before.

Credentials for the agents on a machine go in the vault scoped to the
target (`target_id`); a one-time interactive sign-in kept in the
machine's home works too, where the plugin keeps the data.

### The Docker plugin

A container per machine on one Docker host, reached over SSH at a port
published on the host's address (`bind_address`: its tailnet IP, or
`127.0.0.1` when loomuxd runs on the docker host itself). The plugin
reaches the engine over SSH too, as a user in the docker group, with
its own key (**Generate** in the install form, then add the public half
to that user's `authorized_keys`), or through the engine's local
socket. **The docker group is root on that host** and the plugin's
manifest says so; it uses a fixed set of engine endpoints, listed in
its README, and labels everything it makes.

The first check reports `host_key_unpinned` with the host's key type,
fingerprint and the line to trust: put it in `ssh_host_key` and check
again. Until then the plugin never connects.

Machines' sshd ports come from the docker host's ephemeral range unless
you set `port_range` (LOOM-220), such as `32000-32099`. Allow that range
from loomuxd in the host's firewall or tailnet ACL; it must hold at
least `max_environments` ports. Each machine keeps its port for life.
Give two plugin instances on one host separate ranges.

What Docker can't give: no network isolation (a machine can reach the
LAN and the tailnet its host is on; the plugin offers no `egress`
choice, since Docker publishes no port on an internal network), no
quota beyond each container's limits (`max_environments` is the cap),
no admission control (the plugin asserts its own container flags, and
a test pins them). The docker host's own security is yours.

## Writing a plugin

Implement `plugins/sdk.Plugin` and call `sdk.Main`; ship `plugin.json`
beside the executable `loomux-plugin-<name>`. `plugins/fake` is a
complete example, and `plugins/plugintest.Run` is the conformance suite
yours must pass. The protocol is JSON-RPC 2.0 with `Content-Length`
framing (the LSP/MCP convention), so a plugin can be written in any
language; the methods are in `plugins/protocol`. A plugin whose offer depends on the
machine's name (as the Kubernetes plugin's egress `trusted` does) also
implements `sdk.NamedDescriber`, so `targets.describe` with a `name`
answers for that machine (LOOM-216); a machine proposed from chat is
offered `trusted` only that way.
