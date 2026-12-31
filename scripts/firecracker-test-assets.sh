#!/usr/bin/env bash
# Downloads a Firecracker release, a guest kernel and an ext4 rootfs from
# Firecracker's CI artifacts for the integration tests. Run as root so the
# rootfs keeps its file ownership.
#
# Usage: scripts/firecracker-test-assets.sh <output-dir>
# The versions are fixed, so that their checksums can be compared. To use newer ones, change
# them here with their checksums.
set -euo pipefail

OUT="${1:?usage: $0 <output-dir>}"
ARCH="$(uname -m)"
FIRECRACKER=v1.19.0
KERNEL=6.18.69
ARTIFACTS="https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/20261230-4c4355622379-0/${ARCH}"
RELEASE="https://github.com/firecracker-microvm/firecracker/releases/download/${FIRECRACKER}"

case "$ARCH" in
  x86_64) sums="\
400ed33374acad0ab938d0462bfcc4b86a972ea0ae36c8caaab2cf9dc9df5d4a  firecracker.tgz
a511a79233110a04fd1b5488cf9eb39730b19ac32048786b36ec2051574e21d0  vmlinux
64b3dd53764d254ccf2e64324c951c7105db8ae55222e73ba414ce2b15f13160  rootfs.squashfs" ;;
  aarch64) sums="\
73ff6d342a3a318c8c233325dbcbc422ee40713ea174d53c190bf76cd2f6d19d  firecracker.tgz
151d47fd89bbda0eabcb48fc4917ae72580d39a2c890a1870d2b2913c37613b1  vmlinux
77a73692423b2e33315d745ec40e26550ed6c6692a2173af42021b21ffde6141  rootfs.squashfs" ;;
  *) echo "no test files for ${ARCH}" >&2; exit 1 ;;
esac

mkdir -p "$OUT"
cd "$OUT"
# The files only get their final names once all of them are checked and complete
tmp="$(mktemp -d "$PWD/download.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"

curl -fsSL -o firecracker.tgz "$RELEASE/firecracker-${FIRECRACKER}-${ARCH}.tgz"
curl -fsSL -o vmlinux "$ARTIFACTS/vmlinux-${KERNEL}"
curl -fsSL -o rootfs.squashfs "$ARTIFACTS/ubuntu-24.04.squashfs"
sha256sum -c --strict <<<"$sums"

tar -xzf firecracker.tgz
mv "release-${FIRECRACKER}-${ARCH}/firecracker-${FIRECRACKER}-${ARCH}" firecracker
chmod +x firecracker

# The CI rootfs is squashfs; the backend needs ext4
unsquashfs -q rootfs.squashfs
truncate -s 1G rootfs.ext4
mkfs.ext4 -q -F -d squashfs-root rootfs.ext4

mv firecracker vmlinux rootfs.ext4 ..
ls -la ../firecracker ../vmlinux ../rootfs.ext4
