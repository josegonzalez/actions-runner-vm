#!/usr/bin/env bash
# Installs Kata Containers and registers it as a Docker runtime named kata, for
# the integration tests. Run as root. Restarts Docker.
#
# Usage: scripts/kata-setup.sh
# Set KATA_VERSION (e.g. 4.5.0) to pick the release.
set -euo pipefail

KATA_VERSION="${KATA_VERSION:-4.5.0}"
RELEASES="https://github.com/kata-containers/kata-containers/releases/download"
# Kata's default runtime. The older one in kata-go-static loses output of commands
SHIM=/opt/kata/runtime-rs/bin/containerd-shim-kata-v2
CONFIG=/opt/kata/share/defaults/kata-containers/runtime-rs/configuration-qemu-runtime-rs.toml

if [[ "$(id -u)" != 0 ]]; then
  echo "must run as root" >&2
  exit 1
fi

apt-get update
apt-get install -y curl jq zstd

echo "kata ${KATA_VERSION}"
curl -fsSL "$RELEASES/${KATA_VERSION}/kata-static-${KATA_VERSION}-$(dpkg --print-architecture).tar.zst" \
  | tar --zstd -x -C /
for file in "$SHIM" "$CONFIG"; do
  if [[ ! -e "$file" ]]; then
    echo "${file} is missing from the Kata release" >&2
    exit 1
  fi
done
# Kata talks to its VMs over vsock, and vhost_net is for their network
modprobe -a vhost_vsock vhost_net

# Docker does not start with a broken daemon.json, so the new content is checked first
daemon=/etc/docker/daemon.json
new="$(mktemp /tmp/arvm-kata.XXXXXX)"
trap 'rm -f "$new"' EXIT
if [[ -e "$daemon" ]]; then cat "$daemon"; fi \
  | jq -s --arg shim "$SHIM" --arg config "$CONFIG" \
    'if length == 0 then {}
    elif length == 1 and (.[0] | type) == "object" then .[0]
    else error("daemon.json must have one JSON object") end
    | .runtimes.kata = {"runtimeType": $shim, "options": {"ConfigPath": $config}}' >"$new"
dockerd --validate --config-file "$new"
mkdir -p /etc/docker
if [[ -e "$daemon" ]]; then
  backup="$(mktemp "$daemon.arvm-backup.XXXXXX")"
  cp -p "$daemon" "$backup"
  echo "saved the current ${daemon} as ${backup}"
fi
cat "$new" >"$daemon"

systemctl restart docker
docker info --format '{{json .Runtimes}}' | jq -e 'has("kata")' >/dev/null || {
  echo "Docker did not register the kata runtime" >&2
  exit 1
}
