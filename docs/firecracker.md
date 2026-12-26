# Firecracker

The `firecracker` backend runs each runner as a [Firecracker](https://firecracker-microvm.github.io/) microVM on the host that runs arvm. Use it when jobs need the isolation of a VM and you do not want to run Incus or LXD.

Firecracker only starts VMs. It does not manage images or networks, so arvm does. For each VM, arvm prepares a root filesystem, creates a TAP device with an address from a private subnet, boots the VM, and runs commands in it over SSH with a key it generates. These connections do not use the SSH configuration of the host or of the user that runs arvm. This is why the backend needs root and has more requirements than the others.

Remote hosts are not supported. Only one `firecracker` backend can be configured, but several pools can share it.

## Host requirements

- Linux with `/dev/kvm`, and arvm running as root
- The `firecracker` binary
- A guest kernel
- e2fsprogs (`mkfs.ext4`, `e2fsck` and `resize2fs`), iproute2, iptables and the OpenSSH client
- Docker, only if you use OCI images

The guest kernel is an uncompressed `vmlinux` on x86_64 and a PE `Image` on aarch64. It must be built with `CONFIG_IP_PNP`, because the guest's network is configured with the kernel's `ip=` argument. Docker in the VM also needs overlay, bridge, netfilter and cgroup support. The kernels from Firecracker's [getting started guide](https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md) work.

arvm does not use Firecracker's [jailer](https://github.com/firecracker-microvm/firecracker/blob/main/docs/jailer.md), so the VM process itself runs as root, without that extra layer of protection.

## Configuration

```yaml
backends:
  - name: firecracker-local
    type: firecracker
    settings:
      kernel: /var/lib/arvm/vmlinux

pools:
  - name: fc-runners
    backend: firecracker-local
    labels: [self-hosted, linux, x64]
    instance:
      image: /var/lib/arvm/rootfs.ext4
      cpus: 2
      memory_mb: 4096
      disk_gb: 20
    max_runners: 4
    ephemeral: true
```

Pool names may only contain lowercase letters, digits and `-`, and be at most 49 characters long, because runner names become the VM's hostname. `instance.arch` is ignored, since VMs use the host's architecture.

These are the backend's `settings`. All of them are strings, so write `nat` in quotes in TOML and JSON files:

| Setting | Default | Description |
|---------|---------|-------------|
| `kernel` | Required | Path to the guest kernel. |
| `firecracker` | `firecracker` | Path to the Firecracker binary. |
| `boot_args` | `console=ttyS0 reboot=k panic=1 pci=off` | Kernel arguments. arvm appends `ip=`. On aarch64, you may add `keep_bootcon`. |
| `subnet` | `172.16.0.0/16` | IPv4 subnet, split into one /30 per VM. Change it if it overlaps with your network. |
| `nameserver` | `1.1.1.1` | DNS server for the guests. |
| `nat` | `true` | Enable IP forwarding and NAT for `subnet`. |
| `data_dir` | `<global.data_dir>/firecracker` | Where keys, cached images and VM files are kept. |

## Images

`instance.image` is either a root filesystem or an OCI image:

- An absolute path, or a name ending in `.ext4`, is an ext4 root filesystem. Firecracker's quickstart images are squashfs and have to be converted first.
- Anything else is an OCI image. arvm takes it from the local Docker image store or pulls it, exports it to an ext4 file, and caches that under `data_dir/images`.

Each VM gets its own copy, grown to `instance.disk_gb` (10 by default) and deleted with the VM. A pool can [limit the speed](backends.md#disk-and-network-speed) of the disk and the network.

The guest must have:

- An init such as systemd
- `sshd`, enabled and accepting root logins with keys
- `bash`, `curl`, `tar`, and preferably `sudo`, which arvm otherwise installs [in each VM](backends.md#the-user-that-runs-jobs). It can also [contain the Actions runner](backends.md#images-that-contain-the-runner)
- Nothing that manages `eth0`, such as netplan, systemd-networkd or a DHCP client, because the kernel has already configured it

Images made for Docker have no init, so most need a few packages added. `systemd-sysv` provides `/sbin/init`, while the `systemd` package alone does not:

```dockerfile
FROM ubuntu:22.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends systemd-sysv openssh-server ca-certificates curl tar sudo \
 && systemctl enable ssh \
 && rm -rf /var/lib/apt/lists/*
```

arvm writes `/root/.ssh/authorized_keys`, `/etc/resolv.conf`, `/etc/hostname` and `/etc/hosts` into each copy, replacing what the image has there.

### cloud-init

To use [`instance.user_data`](backends.md#installing-packages-with-cloud-init), the image must also contain cloud-init. On Ubuntu, it needs `lsb-release` to install packages, which `--no-install-recommends` leaves out:

```dockerfile
RUN apt-get update \
 && apt-get install -y --no-install-recommends cloud-init lsb-release \
 && rm -rf /var/lib/apt/lists/*
```

For pools with `user_data`, arvm writes the file into each copy as a [NoCloud](https://cloudinit.readthedocs.io/en/latest/reference/datasources/nocloud.html) seed. It also writes `/etc/cloud/cloud.cfg.d/99-arvm.cfg`, which keeps cloud-init from configuring `eth0` and from resizing the root filesystem, since arvm has already done both.

### Docker in the VM

For workflows that use Docker, set `instance.nested: true` to install it in each VM, or include it in the image. With `nested`, arvm waits up to two minutes for the Docker daemon to respond before it starts the runner, and the runner fails if it does not. Set it also if the image includes Docker, so that no job starts before the daemon.

## Networking

With `nat` enabled, arvm changes the host's network settings so that VMs can reach the internet:

- It turns on `net.ipv4.ip_forward`.
- It adds an iptables `MASQUERADE` rule for `subnet` in the `nat` table.
- It accepts traffic from the subnet and replies to it. Docker sets the `FORWARD` policy to `DROP`, so these rules go into Docker's `DOCKER-USER` chain if it exists, and into `FORWARD` otherwise.

Set `nat: "false"` to manage routing yourself.

## Running under systemd

The [service file](systemd.md) that ships with arvm runs as an unprivileged user with hardening options that block this backend:

- `PrivateDevices` hides `/dev/kvm`, and the TAP and loop devices.
- `ProtectKernelTunables` blocks `sysctl`.
- `ProtectKernelModules` blocks loading `tun`, `loop` and `nf_nat`.
- `ProtectSystem=strict` makes `/run` read-only, so iptables cannot take its lock.
- `RestrictSUIDSGID` makes `tar` fail on the setuid binaries in OCI images.
- `KillMode=control-group`, the default, stops every VM when arvm restarts.

Add a drop-in such as `/etc/systemd/system/arvm.service.d/firecracker.conf`:

```ini
[Service]
User=root
Group=root
PrivateDevices=no
ProtectKernelTunables=no
ProtectKernelModules=no
NoNewPrivileges=no
RestrictNamespaces=no
RestrictSUIDSGID=no
ProtectSystem=full
ReadWritePaths=/var/lib/arvm
KillMode=process
```

Then load it:

```bash
sudo systemctl daemon-reload
sudo systemctl restart arvm
```

If `data_dir` is outside `/var/lib/arvm`, add it to `ReadWritePaths`. With `KillMode=process`, VMs and their jobs keep running while arvm restarts.

## Troubleshooting

Each VM writes its serial console to a log, which shows kernel and boot problems:

```text
<data_dir>/instances/<runner name>/console.log
```

The log is deleted with the VM. Jobs can write to it too, so arvm checks its size at startup and every 10 seconds, and empties it if it is larger than 16 MiB. Everything written before that is lost, also for a runner that could not be provisioned. The log can be larger for a short time between two checks, and nothing is checked while arvm is stopped.

If a runner could not be provisioned, arvm keeps the end of the log in the [runner's logs](http-api.md#runner-logs).

## See also

- [Backends](backends.md) - how Firecracker compares to the other backends
- [Running as a service](systemd.md) - installing the service that the drop-in changes
- [Nested containers](nested-containers.md) - Docker inside runners
- [Development](development.md#integration-tests) - scripts that download a kernel and test images
