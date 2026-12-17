#!/usr/bin/env bash
# Downloads a Firecracker release, a guest kernel and an ext4 rootfs from
# Firecracker's CI artifacts for the integration tests. Run as root so the
# rootfs keeps its file ownership.
#
# Usage: scripts/firecracker-test-assets.sh <output-dir>
# Set FIRECRACKER_VERSION (e.g. v1.10.1) to pin the release.
set -euo pipefail

OUT="${1:?usage: $0 <output-dir>}"
ARCH="$(uname -m)"
S3="https://s3.amazonaws.com/spec.ccfc.min"
RELEASES="https://github.com/firecracker-microvm/firecracker/releases"

mkdir -p "$OUT"
cd "$OUT"

version="${FIRECRACKER_VERSION:-}"
if [[ -z "$version" ]]; then
  version="$(basename "$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$RELEASES/latest")")"
fi
echo "firecracker ${version}"
curl -fsSL "$RELEASES/download/${version}/firecracker-${version}-${ARCH}.tgz" | tar -xz
mv "release-${version}-${ARCH}/firecracker-${version}-${ARCH}" firecracker
rm -rf "release-${version}-${ARCH}"
chmod +x firecracker

prefix="$(curl -fsSL "$S3?list-type=2&prefix=firecracker-ci/&delimiter=/" \
  | grep -oP "(?<=<Prefix>)firecracker-ci/[0-9]{8}-[^/]+/(?=</Prefix>)" \
  | sort | tail -1)"
echo "artifacts ${prefix}"

kernel_key="$(curl -fsSL "$S3?list-type=2&prefix=${prefix}${ARCH}/vmlinux-" \
  | grep -oP "(?<=<Key>)(${prefix}${ARCH}/vmlinux-[0-9]+\.[0-9]+\.[0-9]{1,3})(?=</Key>)" \
  | sort -V | tail -1)"
curl -fsSL -o vmlinux "$S3/${kernel_key}"
echo "kernel ${kernel_key}"

rootfs_key="$(curl -fsSL "$S3?list-type=2&prefix=${prefix}${ARCH}/ubuntu-" \
  | grep -oP "(?<=<Key>)(${prefix}${ARCH}/ubuntu-[0-9]+\.[0-9]+\.squashfs)(?=</Key>)" \
  | sort -V | tail -1)"
curl -fsSL -o rootfs.squashfs "$S3/${rootfs_key}"
echo "rootfs ${rootfs_key}"

# The CI rootfs is squashfs; the backend needs ext4
rm -rf squashfs-root
unsquashfs -q rootfs.squashfs
truncate -s 1G rootfs.ext4
mkfs.ext4 -q -F -d squashfs-root rootfs.ext4
rm -rf squashfs-root rootfs.squashfs

ls -la "$OUT"
