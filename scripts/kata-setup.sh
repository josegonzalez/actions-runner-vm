#!/usr/bin/env bash
# Installs Kata Containers and registers it as a Docker runtime named kata, for
# the integration tests. Run as root. Restarts Docker.
#
# Usage: scripts/kata-setup.sh
# Set KATA_VERSION (e.g. 4.5.0) to pick the release.
set -euo pipefail

KATA_VERSION="${KATA_VERSION:-4.5.0}"
RELEASES="https://github.com/kata-containers/kata-containers/releases/download"
SHIM=/opt/kata/bin/containerd-shim-kata-v2

if [[ "$(id -u)" != 0 ]]; then
  echo "must run as root" >&2
  exit 1
fi

apt-get update
apt-get install -y curl jq zstd

echo "kata ${KATA_VERSION}"
curl -fsSL "$RELEASES/${KATA_VERSION}/kata-go-static-${KATA_VERSION}-$(dpkg --print-architecture).tar.zst" \
  | tar --zstd -x -C /
if [[ ! -e "$SHIM" ]]; then
  echo "${SHIM} is missing from the Kata release" >&2
  exit 1
fi
# containerd finds the shim for io.containerd.kata.v2 by its name in PATH
ln -sf "$SHIM" /usr/local/bin/containerd-shim-kata-v2
# Kata talks to its VMs over vsock
modprobe vhost_vsock

mkdir -p /etc/docker
current='{}'
if [[ -s /etc/docker/daemon.json ]]; then
  cp /etc/docker/daemon.json /etc/docker/daemon.json.arvm-backup
  current="$(cat /etc/docker/daemon.json)"
fi
jq '. * {"runtimes": {"kata": {"runtimeType": "io.containerd.kata.v2"}}}' \
  <<<"$current" >/etc/docker/daemon.json

systemctl restart docker
docker info --format '{{json .Runtimes}}' | jq -e 'has("kata")' >/dev/null || {
  echo "Docker did not register the kata runtime" >&2
  exit 1
}
