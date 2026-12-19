#!/bin/sh
# Container entrypoint for loomuxd (LOOM-52).
#
# Its only job is to materialise $HOME/.ssh before exec'ing the server.
#
# Why this exists at all: loomuxd reaches remote targets by exec'ing the
# ssh(1) binary (targets/remote.go), and production constructs the remote
# executor with no options — see targets/targets.go and the RemoteOption
# doc comment, which states outright that real targets "resolve via the
# user's own ~/.ssh/config". So ~/.ssh *is* the configuration surface:
# the identity, the SOCKS5 ProxyCommand for a userspace-mode Tailscale
# sidecar, and the pre-seeded known_hosts all live there.
#
# And ~/.ssh cannot simply be the Secret mount. ssh refuses a private key
# that is group/world-readable or not owned by the caller, and a Kubernetes
# Secret volume lands root-owned, mode 0644, on a read-only filesystem.
# Copying is what fixes the ownership: cp creates the destination as the
# running uid, so no chown (and no root) is needed.
set -eu

SSH_SRC="${LOOMUX_SSH_SOURCE:-/etc/loomux/ssh}"
SSH_DIR="${HOME:-/home/loomux}/.ssh"
LOOMUXD=/usr/local/bin/loomuxd

warn() { echo "loomux-entrypoint: $*" >&2; }

# `docker run <image> -hash-password` passes loomuxd's own flags; accept
# `docker run <image> loomuxd -hash-password` too, rather than running
# `loomuxd loomuxd …`, whose flag parsing would stop at the stray word and
# start the server instead.
if [ "${1:-}" = loomuxd ]; then
	shift
fi

# A one-shot utility (hashing a password, the version, the help, the
# agents client) reaches no target: it gets no SSH set-up, and so prints
# nothing of its own around the utility's output (LOOM-349). The flags
# are read as loomuxd's flag package reads them: up to the first
# argument that isn't a flag, a flag that takes a value consuming the
# next argument unless given as -flag=value, a boolean one set by -flag
# or -flag=true (1, t, T, TRUE, True) and the last of its values the
# one that counts, and -h or -help asking for the help whatever follows.
truthy() {
	case "$1" in
	1 | t | T | true | TRUE | True) return 0 ;;
	esac
	return 1
}
agents=""
if [ "${1:-}" = agents ]; then
	agents=1
fi
hash=""
version=""
help=""
value=""
for arg in "$@"; do
	if [ -n "${value}" ]; then
		value=""
		continue
	fi
	case "${arg}" in
	--) break ;;
	-message | --message | -conversation | --conversation | -workspace-hint | --workspace-hint) value=1 ;;
	-hash-password | --hash-password) hash=1 ;;
	-hash-password=* | --hash-password=*) if truthy "${arg#*=}"; then hash=1; else hash=""; fi ;;
	-version | --version) version=1 ;;
	-version=* | --version=*) if truthy "${arg#*=}"; then version=1; else version=""; fi ;;
	-h | --h | -help | --help | -h=* | --h=* | -help=* | --help=*) help=1 ;;
	-*) ;;
	*) break ;;
	esac
done
if [ -n "${agents}${hash}${version}${help}" ]; then
	exec "${LOOMUXD}" "$@"
fi

if [ -d "${SSH_SRC}" ]; then
	mkdir -p "${SSH_DIR}"
	chmod 0700 "${SSH_DIR}"

	copied=""
	# A Secret volume's entries are symlinks into ..data/, so -L is
	# required; the dot-prefixed bookkeeping entries never match the glob.
	for src in "${SSH_SRC}"/*; do
		[ -f "${src}" ] || continue
		name="$(basename "${src}")"
		cp -L "${src}" "${SSH_DIR}/${name}"
		chmod 0600 "${SSH_DIR}/${name}"
		copied="${copied} ${name}"
	done

	if [ -z "${copied}" ]; then
		warn "WARNING: ${SSH_SRC} exists but is empty — no SSH material installed."
	else
		warn "installed into ${SSH_DIR}:${copied}"
	fi

	# Worth its own warning because the failure is both certain and
	# late: production runs ssh with BatchMode=yes and no
	# StrictHostKeyChecking override, so an unknown host key is not a
	# prompt, it is a refusal — and it surfaces as a dispatch failing
	# minutes or hours after a deploy that looked healthy.
	if [ -n "${copied}" ] && [ ! -f "${SSH_DIR}/known_hosts" ]; then
		warn "WARNING: no known_hosts in ${SSH_SRC}. Every remote dispatch will fail with"
		warn "         'Host key verification failed' — BatchMode=yes cannot prompt to accept"
		warn "         a key. Pre-seed it with ssh-keyscan; see docs/deploy/ssh.md."
	fi
else
	# Not a problem in itself: machines a target-provider plugin makes
	# (Docker, Kubernetes) and targets with a Loomux-managed key bring
	# their own keys. Only targets configured by hand need the mount.
	warn "no ${SSH_SRC}: no hand-written SSH config installed. Plugin machines (Docker, Kubernetes)"
	warn "and targets with a Loomux-managed key don't need it; see docs/deploy/ssh.md for the others."
fi

exec "${LOOMUXD}" "$@"
