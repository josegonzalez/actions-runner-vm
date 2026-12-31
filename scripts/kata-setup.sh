#!/usr/bin/env bash
# Installs Kata Containers and registers it as a Docker runtime named kata, for
# the integration tests. Run as root. Restarts Docker.
#
# Usage: scripts/kata-setup.sh
# Set KATA_VERSION (e.g. 4.5.0) to pick the release. If its checksum is not below, also
# set KATA_SHA256 to the one of its kata-static archive for this architecture.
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

archive="kata-static-${KATA_VERSION}-$(dpkg --print-architecture).tar.zst"
case "$archive" in
  kata-static-4.5.0-amd64.tar.zst) sum=959bbddf993cfb1d6ea2be6f1247f580d0ce6a27e6e1f63a9622b0cb751e10ad ;;
  kata-static-4.5.0-arm64.tar.zst) sum=d973644884a1fcb3bcb754479695b0606c565a71ecfb1c2e8e7470b06df0528f ;;
  *) sum="${KATA_SHA256:?must be the SHA-256 checksum of ${archive}, which is not in this script}" ;;
esac

apt-get update
apt-get install -y curl jq zstd

echo "kata ${KATA_VERSION}"
# Not /tmp, which can be in memory
tmp="$(mktemp -d /var/tmp/arvm-kata.XXXXXX)"
trap 'rm -rf "$tmp"' EXIT
curl -fsSL -o "$tmp/$archive" "$RELEASES/${KATA_VERSION}/$archive"
echo "$sum  $tmp/$archive" | sha256sum -c --strict -
tar --zstd -x -C / -f "$tmp/$archive"
rm "$tmp/$archive"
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
new="$tmp/daemon.json"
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
